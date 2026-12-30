package node

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// The S3 API: object storage the way existing tools speak it, at
// /_serv/s3/{bucket}/{key} (path style). An object is stored like a file of
// the site, under ObjectPrefix, as blobs in the log. So it is on the chain,
// and whoever runs or reads the app can read it: there are no objects that
// are kept from them. Signatures of requests are not checked; who may
// write is decided by who can reach the node, as for its other services.
//
// There: put, get (with ranges), head and delete of an object, lists of
// objects (both versions, with prefix and delimiter) and of buckets. A
// bucket is there as soon as it holds an object. Not there: multipart
// uploads, copies, versions, tags, access rules, times of change.

// ObjectPrefix is where objects are among the files of the site.
const ObjectPrefix = ".s3/"

// MaxObject is the largest object, in bytes.
const MaxObject = 16 << 20

const s3Root = "/_serv/s3/"

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// epoch stands in for the time of change, which is not stored.
var epoch = time.Unix(0, 0).UTC()

type s3Error struct {
	XMLName xml.Name `xml:"Error"`
	Code    string
	Message string
}

func s3Fail(w http.ResponseWriter, status int, code, message string) {
	s3XML(w, status, s3Error{Code: code, Message: message})
}

// s3NotWritten answers for a write that gave err: with what is said of a
// failure, or that its outcome is not known.
func s3NotWritten(w http.ResponseWriter, err error, failed string) {
	if errors.Is(err, chain.ErrSent) {
		s3Fail(w, http.StatusGatewayTimeout, "InternalError", unknownOutcome)
		return
	}
	s3Fail(w, http.StatusBadGateway, "InternalError", failed)
}

func s3XML(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, xml.Header) // a failed write to the client has no one to report to
	_ = xml.NewEncoder(w).Encode(v)
}

// etag names the content of an object: equal content, equal tag.
func etag(parts [][32]byte) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p[:])
	}
	// The "-1" says it is not an MD5 of the content, which tools would otherwise check it against.
	return `"` + hex.EncodeToString(h.Sum(nil)[:16]) + `-1"`
}

func (n *Node) serveS3(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, strings.TrimSuffix(s3Root, "/")), "/")
	bucket, key, _ := strings.Cut(rest, "/") // the key as it is: it may end in a slash
	for name := range r.URL.Query() {
		if notThere[name] {
			// Without this a call about an object's tags would read or replace the object itself.
			s3Fail(w, http.StatusNotImplemented, "NotImplemented", "\""+name+"\" is not there yet")
			return
		}
	}
	switch {
	case bucket == "":
		if r.Method != http.MethodGet {
			s3Fail(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "only a list of buckets is here")
			return
		}
		n.listBuckets(w)
	case !bucketName.MatchString(bucket):
		s3Fail(w, http.StatusBadRequest, "InvalidBucketName", "a bucket name is 3 to 63 lower-case letters, digits, dots and hyphens")
	case key == "":
		switch r.Method {
		case http.MethodGet:
			n.listObjects(w, r, bucket)
		case http.MethodPut, http.MethodHead: // a bucket is there as soon as it holds an object
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			if n.hasObjects(bucket) {
				s3Fail(w, http.StatusConflict, "BucketNotEmpty", "the bucket still holds objects")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			s3Fail(w, http.StatusNotImplemented, "NotImplemented", "this call on a bucket is not there yet")
		}
	default:
		path := ObjectPrefix + bucket + "/" + key
		if len(path) > state.MaxKey {
			s3Fail(w, http.StatusBadRequest, "KeyTooLongError", "bucket and key together are too long")
			return
		}
		if !goodKey(key) {
			s3Fail(w, http.StatusBadRequest, "InvalidArgument", "a key has no control characters and no part that is empty, \".\" or \"..\"")
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			n.getObject(w, r, path)
		case http.MethodPut:
			n.putObject(w, r, path)
		case http.MethodDelete:
			n.deleteObject(w, r, path)
		default:
			s3Fail(w, http.StatusNotImplemented, "NotImplemented", "multipart uploads are not there yet")
		}
	}
}

// notThere are the questions about a bucket or an object that have no answer yet.
var notThere = map[string]bool{
	"acl": true, "attributes": true, "cors": true, "delete": true, "encryption": true, "legal-hold": true,
	"lifecycle": true, "location": true, "object-lock": true, "partNumber": true, "policy": true,
	"replication": true, "restore": true, "retention": true, "select": true, "tagging": true,
	"torrent": true, "uploadId": true, "uploads": true, "versionId": true, "versioning": true,
	"versions": true, "website": true,
}

// goodKey reports whether a key can be stored and asked for again under the
// same name: a web address with an empty part, "." or ".." is rewritten on
// its way here.
func goodKey(key string) bool {
	parts := strings.Split(key, "/")
	for i, part := range parts {
		if part == "." || part == ".." || part == "" && i < len(parts)-1 {
			return false
		}
	}
	return !strings.ContainsFunc(key, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func (n *Node) hasObjects(bucket string) bool {
	var found bool
	n.View(func(m *state.Machine) {
		found = slices.ContainsFunc(m.SitePaths(), func(p string) bool { return strings.HasPrefix(p, ObjectPrefix+bucket+"/") })
	})
	return found
}

func (n *Node) getObject(w http.ResponseWriter, r *http.Request, path string) {
	var f state.SiteFile
	var parts [][]byte
	var ok bool
	n.View(func(m *state.Machine) {
		if f, ok = m.Site(path); ok {
			parts, _, _ = m.SiteData(path)
		}
	})
	if !ok {
		s3Fail(w, http.StatusNotFound, "NoSuchKey", "there is no object with this key")
		return
	}
	w.Header().Set("Content-Type", f.ContentType)
	// An object is what somebody uploaded: a browser must not run it as a page of this node.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("ETag", etag(f.Parts))
	w.Header().Set("Last-Modified", epoch.Format(http.TimeFormat)) // tools need one; the time of change is not stored
	http.ServeContent(w, r, "", time.Time{}, newPieces(parts))     // ranges, HEAD, If-None-Match
}

// body reads the object from a request. Newer tools send it in pieces with
// a size line before each ("aws-chunked"); those are taken apart here.
var errTooLarge = errors.New("an object is at most " + strconv.Itoa(MaxObject) + " bytes")

func body(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	limited := http.MaxBytesReader(w, r.Body, 2*MaxObject)
	if r.ContentLength > 2*MaxObject {
		return nil, errTooLarge
	}
	chunked := strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") ||
		strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-")
	if !chunked {
		data, err := io.ReadAll(io.LimitReader(limited, MaxObject+1))
		if len(data) > MaxObject {
			return nil, errTooLarge
		}
		return data, err
	}
	var out []byte
	in := bufio.NewReader(limited)
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return nil, errors.New("the body ends inside a piece")
		}
		size, _, _ := strings.Cut(strings.TrimSpace(line), ";") // a signature of the piece may follow
		n, err := strconv.ParseUint(size, 16, 32)
		if err != nil {
			return nil, errors.New("a piece of the body has no size")
		}
		if n > MaxObject {
			return nil, errTooLarge
		}
		if n == 0 {
			return out, nil // what follows are checksums, which are not kept
		}
		if len(out)+int(n) > MaxObject {
			return nil, errTooLarge
		}
		piece := make([]byte, n+2) // the piece and its line end
		if _, err := io.ReadFull(in, piece); err != nil || string(piece[n:]) != "\r\n" {
			return nil, errors.New("the body ends inside a piece")
		}
		out = append(out, piece[:n]...)
	}
}

func (n *Node) putObject(w http.ResponseWriter, r *http.Request, path string) {
	if r.Header.Get("X-Amz-Copy-Source") != "" || r.URL.Query().Has("partNumber") {
		s3Fail(w, http.StatusNotImplemented, "NotImplemented", "copies and multipart uploads are not there yet")
		return
	}
	data, err := body(w, r)
	if errors.Is(err, errTooLarge) {
		s3Fail(w, http.StatusRequestEntityTooLarge, "EntityTooLarge", err.Error())
		return
	}
	if err != nil {
		s3Fail(w, http.StatusBadRequest, "IncompleteBody", err.Error())
		return
	}
	ctype := r.Header.Get("Content-Type")
	if ctype == "" {
		ctype = "binary/octet-stream"
	}
	// Checked before the first write: every entry is paid for, also those of a put that then fails.
	if len(ctype) > 255 || strings.ContainsFunc(ctype, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		s3Fail(w, http.StatusBadRequest, "InvalidArgument", "the content type is too long or has control characters")
		return
	}
	var parts [][32]byte
	for chunk := range slices.Chunk(data, state.MaxValue) {
		sum := sha256.Sum256(chunk)
		parts = append(parts, sum)
		var have bool
		n.View(func(m *state.Machine) { have = m.HasBlob(sum) })
		if have {
			continue
		}
		if _, err := n.Write(r.Context(), state.EncodeBlobPut(chunk)); err != nil {
			s3NotWritten(w, err, "the object could not be written to the log")
			return
		}
	}
	var cur state.SiteFile
	var exists bool
	n.View(func(m *state.Machine) { cur, exists = m.Site(path) })
	if exists && cur.ContentType == ctype && slices.Equal(cur.Parts, parts) {
		w.Header().Set("ETag", etag(parts)) // the same object again: nothing to write, nothing to pay
		w.WriteHeader(http.StatusOK)
		return
	}
	if _, err := n.Write(r.Context(), state.EncodeSitePut(path, ctype, parts)); err != nil {
		if errors.Is(err, state.ErrBadEntry) {
			s3Fail(w, http.StatusBadRequest, "InvalidArgument", err.Error())
			return
		}
		s3NotWritten(w, err, "the object could not be written to the log")
		return
	}
	w.Header().Set("ETag", etag(parts))
	w.WriteHeader(http.StatusOK)
}

func (n *Node) deleteObject(w http.ResponseWriter, r *http.Request, path string) {
	var ok bool
	n.View(func(m *state.Machine) { _, ok = m.Site(path) })
	if ok {
		if _, err := n.Write(r.Context(), state.EncodeSiteDel(path)); err != nil {
			s3NotWritten(w, err, "the object could not be removed")
			return
		}
	}
	w.WriteHeader(http.StatusNoContent) // also for an object that was not there, as S3 does
}

type s3Object struct {
	Key          string
	LastModified string
	ETag         string
	Size         int
	StorageClass string
}

type s3Prefix struct{ Prefix string }

type s3List struct {
	XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name                  string
	Prefix                string
	Delimiter             string `xml:",omitempty"`
	MaxKeys               int
	KeyCount              int
	IsTruncated           bool
	NextContinuationToken string     `xml:",omitempty"`
	NextMarker            string     `xml:",omitempty"`
	Contents              []s3Object `xml:"Contents"`
	CommonPrefixes        []s3Prefix `xml:"CommonPrefixes"`
}

func (n *Node) listObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix, delimiter := q.Get("prefix"), q.Get("delimiter")
	after := q.Get("continuation-token")
	for _, name := range []string{"start-after", "marker"} {
		if after == "" {
			after = q.Get(name)
		}
	}
	most := 1000
	if v, err := strconv.Atoi(q.Get("max-keys")); err == nil && v >= 0 && v < most {
		most = v
	}
	out := s3List{Name: bucket, Prefix: prefix, Delimiter: delimiter, MaxKeys: most}
	base := ObjectPrefix + bucket + "/"
	n.View(func(m *state.Machine) {
		seen := map[string]bool{}
		for _, path := range m.SitePaths() { // sorted
			key, ok := strings.CutPrefix(path, base)
			if !ok || !strings.HasPrefix(key, prefix) || key <= after {
				continue
			}
			group := ""
			if i := strings.Index(key[len(prefix):], delimiter); delimiter != "" && i >= 0 {
				group = key[:len(prefix)+i+len(delimiter)]
				if seen[group] || after >= group+"\U0010ffff" {
					continue
				}
			}
			if out.KeyCount >= most {
				out.IsTruncated = most > 0 // a list of nothing has no next page
				return
			}
			out.KeyCount++
			out.NextContinuationToken, out.NextMarker = key, key
			if group != "" {
				seen[group] = true
				out.CommonPrefixes = append(out.CommonPrefixes, s3Prefix{group})
				// Everything in the group sorts below this, so the list goes on after it.
				out.NextContinuationToken, out.NextMarker = group+"\U0010ffff", group+"\U0010ffff"
				continue
			}
			f, _ := m.Site(path)
			size := 0
			for _, p := range f.Parts {
				blob, _ := m.Blob(p)
				size += len(blob)
			}
			out.Contents = append(out.Contents, s3Object{Key: key, LastModified: epoch.Format("2006-01-02T15:04:05.000Z"), ETag: etag(f.Parts), Size: size, StorageClass: "STANDARD"})
		}
	})
	if !out.IsTruncated {
		out.NextContinuationToken, out.NextMarker = "", ""
	}
	s3XML(w, http.StatusOK, out)
}

type s3Bucket struct {
	Name         string
	CreationDate string
}

type s3Buckets struct {
	XMLName xml.Name   `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult"`
	Buckets []s3Bucket `xml:"Buckets>Bucket"`
}

func (n *Node) listBuckets(w http.ResponseWriter) {
	var out s3Buckets
	n.View(func(m *state.Machine) {
		for _, path := range m.SitePaths() {
			rest, ok := strings.CutPrefix(path, ObjectPrefix)
			bucket, _, _ := strings.Cut(rest, "/")
			if ok && (len(out.Buckets) == 0 || out.Buckets[len(out.Buckets)-1].Name != bucket) {
				out.Buckets = append(out.Buckets, s3Bucket{Name: bucket, CreationDate: epoch.Format("2006-01-02T15:04:05.000Z")})
			}
		}
	})
	s3XML(w, http.StatusOK, out)
}
