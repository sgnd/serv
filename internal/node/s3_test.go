package node

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// noSlash, as a path, asks for the root of the S3 API without a slash at its end.
const noSlash = "\x00root"

func s3Server(t *testing.T) (*Node, func(method, path string, body []byte, headers ...string) (int, http.Header, string)) {
	t.Helper()
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{}, nil)
	srv := httptest.NewServer(n.Handler())
	t.Cleanup(srv.Close)
	return n, func(method, path string, body []byte, headers ...string) (int, http.Header, string) {
		t.Helper()
		url := srv.URL + "/_serv/s3/" + path
		if path == noSlash {
			url = srv.URL + "/_serv/s3"
		}
		req, err := http.NewRequest(method, url, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close() //nolint:errcheck // a test
		text, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, res.Header, string(text)
	}
}

func TestS3ObjectsComeBackAsTheyWentIn(t *testing.T) {
	n, do := s3Server(t)
	big := bytes.Repeat([]byte("0123456789abcdef"), 10_000) // 160 kB: several blobs

	if code, _, text := do("GET", "photos/cat.txt", nil); code != 404 || !strings.Contains(text, "<Code>NoSuchKey</Code>") {
		t.Errorf("an object that is not there: %d %s", code, text)
	}
	code, head, _ := do("PUT", "photos/cat.txt", []byte("meow"), "Content-Type", "text/plain")
	if code != 200 || head.Get("ETag") == "" {
		t.Fatalf("put: %d, tag %q", code, head.Get("ETag"))
	}
	tag := head.Get("ETag")
	if code, _, _ := do("PUT", "photos/2026/big.bin", big); code != 200 {
		t.Fatalf("put of a large object: %d", code)
	}
	if code, _, _ := do("PUT", "photos/2026/small.bin", []byte{}); code != 200 {
		t.Fatalf("put of an empty object: %d", code)
	}

	code, head, text := do("GET", "photos/cat.txt", nil)
	if code != 200 || text != "meow" || head.Get("Content-Type") != "text/plain" || head.Get("ETag") != tag {
		t.Errorf("get: %d %q, type %q, tag %q", code, text, head.Get("Content-Type"), head.Get("ETag"))
	}
	if code, _, text := do("GET", "photos/2026/big.bin", nil); code != 200 || text != string(big) {
		t.Errorf("the large object came back changed: %d, %d bytes", code, len(text))
	}
	if code, _, text := do("GET", "photos/2026/big.bin", nil, "Range", "bytes=48000-48015"); code != 206 || text != string(big[48000:48016]) {
		t.Errorf("a range: %d %q", code, text)
	}
	if code, head, text := do("HEAD", "photos/cat.txt", nil); code != 200 || text != "" || head.Get("Content-Length") != "4" {
		t.Errorf("head: %d, length %q", code, head.Get("Content-Length"))
	}
	if code, _, _ := do("GET", "photos/cat.txt", nil, "If-None-Match", tag); code != 304 {
		t.Errorf("an unchanged object asked for again: %d", code)
	}

	// Lists.
	_, _, text = do("GET", "photos?list-type=2", nil)
	for _, want := range []string{"<Key>2026/big.bin</Key>", "<Key>2026/small.bin</Key>", "<Key>cat.txt</Key>", "<Size>160000</Size>", "<KeyCount>3</KeyCount>", "<IsTruncated>false</IsTruncated>"} {
		if !strings.Contains(text, want) {
			t.Errorf("the list lacks %s:\n%s", want, text)
		}
	}
	_, _, text = do("GET", "photos?list-type=2&delimiter=/", nil)
	if !strings.Contains(text, "<CommonPrefixes><Prefix>2026/</Prefix></CommonPrefixes>") || strings.Contains(text, "big.bin") || !strings.Contains(text, "<Key>cat.txt</Key>") {
		t.Errorf("the list by folder:\n%s", text)
	}
	_, _, text = do("GET", "photos?list-type=2&prefix=2026/&max-keys=1", nil)
	if !strings.Contains(text, "<IsTruncated>true</IsTruncated>") || !strings.Contains(text, "<NextContinuationToken>2026/big.bin</NextContinuationToken>") {
		t.Errorf("the first page:\n%s", text)
	}
	_, _, text = do("GET", "photos?list-type=2&prefix=2026/&max-keys=1&continuation-token=2026/big.bin", nil)
	if !strings.Contains(text, "<Key>2026/small.bin</Key>") || strings.Contains(text, "big.bin</Key>") || !strings.Contains(text, "<IsTruncated>false</IsTruncated>") {
		t.Errorf("the second page:\n%s", text)
	}
	if _, head, _ := do("HEAD", "photos/cat.txt", nil); head.Get("Last-Modified") == "" {
		t.Error("no time of change: tools refuse to download without one")
	}
	if code, _, text := do("GET", noSlash, nil); code != 200 || !strings.Contains(text, "<Name>photos</Name>") {
		t.Errorf("the list of buckets without a slash at the end: %d %s", code, text)
	}
	if _, _, text = do("GET", "", nil); !strings.Contains(text, "<Name>photos</Name>") {
		t.Errorf("the list of buckets:\n%s", text)
	}

	// The site does not take the objects away, and cannot have files among them.
	if _, err := n.DeploySite(context.Background(), map[string]File{"index.html": {ContentType: "text/html", Data: []byte("hi")}}); err != nil {
		t.Fatal(err)
	}
	if code, _, text := do("GET", "photos/cat.txt", nil); code != 200 || text != "meow" {
		t.Errorf("after a deploy of the site the object is %d %q", code, text)
	}
	if _, err := n.DeploySite(context.Background(), map[string]File{".s3/photos/x": {Data: []byte("x")}}); err == nil {
		t.Error("a site file among the objects was accepted")
	}

	// Delete.
	if code, _, _ := do("DELETE", "photos/cat.txt", nil); code != 204 {
		t.Errorf("delete: %d", code)
	}
	if code, _, _ := do("GET", "photos/cat.txt", nil); code != 404 {
		t.Errorf("a deleted object: %d", code)
	}
	if code, _, _ := do("DELETE", "photos/cat.txt", nil); code != 204 {
		t.Errorf("delete of what is not there: %d", code)
	}
}

// Newer tools send the body in pieces with a size line before each.
func TestS3BodyInPieces(t *testing.T) {
	_, do := s3Server(t)
	pieces := "4;chunk-signature=abc\r\nmeow\r\n3\r\n!!!\r\n0\r\nx-amz-checksum-crc32:AAAAAA==\r\n\r\n"
	if code, _, text := do("PUT", "b-1/k", []byte(pieces), "Content-Encoding", "aws-chunked", "X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER"); code != 200 {
		t.Fatalf("put: %d %s", code, text)
	}
	if _, _, text := do("GET", "b-1/k", nil); text != "meow!!!" {
		t.Errorf("the object is %q", text)
	}
	if code, _, _ := do("PUT", "b-1/cut", []byte("4\r\nme"), "Content-Encoding", "aws-chunked"); code != 400 {
		t.Errorf("a body that ends inside a piece: %d", code)
	}
}

func TestS3Refusals(t *testing.T) {
	_, do := s3Server(t)
	for name, c := range map[string]struct {
		method, path string
		want         int
		headers      []string
	}{
		"a bad bucket name": {"PUT", "Bad_Bucket/k", 400, nil},
		"a key too long":    {"PUT", "bucket/" + strings.Repeat("k", 300), 400, nil},
		"a copy":            {"PUT", "bucket/k", 501, []string{"X-Amz-Copy-Source", "/bucket/other"}},
		"a multipart start": {"POST", "bucket/k?uploads", 501, nil},
	} {
		if code, _, text := do(c.method, c.path, []byte("x"), c.headers...); code != c.want || !strings.Contains(text, "<Error>") {
			t.Errorf("%s: %d %s", name, code, text)
		}
	}
	if code, _, _ := do("PUT", "bucket/huge", make([]byte, MaxObject+1)); code != 413 {
		t.Errorf("an object above the limit: %d", code)
	}
}
