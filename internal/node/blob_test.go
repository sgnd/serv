package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// blobServer gives a way to send requests for blobs to the services of n.
func blobServer(t *testing.T, n *Node) func(method, path string, body []byte) (int, string) {
	t.Helper()
	srv := httptest.NewServer(n.Services())
	t.Cleanup(srv.Close)
	return func(method, path string, body []byte) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+"/_serv/blob"+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		said, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, strings.TrimSpace(string(said))
	}
}

// hasBlob checks that a node that replays the log finds the blob whole, and
// has the state of n.
func hasBlob(t *testing.T, c *chain.Mem, n *Node, blob []byte) {
	t.Helper()
	fresh := New(c, app, chain.Address{}, nil)
	for _, each := range []*Node{n, fresh} {
		if err := each.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if fresh.Status() != n.Status() {
		t.Error("a node that replays the log has another state")
	}
	fresh.View(func(m *state.Machine) {
		if got, ok := m.Blob(sha256.Sum256(blob)); !ok || !bytes.Equal(got, blob) {
			t.Errorf("the blob has %d bytes there (%v), want %d", len(got), ok, len(blob))
		}
	})
}

// A blob larger than an entry goes over several, and is not paid for twice.
func TestALargeBlobOverHTTP(t *testing.T) {
	c := &chain.Mem{}
	n := New(c, app, chain.Address{0xa}, nil)
	do := blobServer(t, n)
	blob := codeOf('a') // three parts
	sum := sha256.Sum256(blob)
	want := hex.EncodeToString(sum[:])
	for range 2 {
		if status, said := do("POST", "", blob); status != http.StatusOK || said != want {
			t.Fatalf("%d %q, want its hash", status, said)
		}
		if got := written(t, c); got != 3 {
			t.Errorf("%d entries were written, want 3", got)
		}
	}
	if status, said := do("GET", "/"+want, nil); status != http.StatusOK || said != string(blob) {
		t.Errorf("read: %d, %d bytes", status, len(said))
	}
	if status, _ := do("POST", "", make([]byte, state.MaxBlob+1)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a blob above the limit: %d", status)
	}
	if got := written(t, c); got != 3 {
		t.Errorf("%d entries were written for a blob above the limit", got-3)
	}
	hasBlob(t, c, n, blob)
}

// An upload that stops goes on from there, also on a node started anew.
func TestABlobGoesOnAfterItStopped(t *testing.T) {
	logged(t)
	c := &cutIn{Mem: &chain.Mem{}, at: 3, then: func() error { return errors.New("https://secret.example: no answer") }}
	blob := codeOf('a')
	status, said := blobServer(t, New(c, app, chain.Address{0xa}, nil))("POST", "", blob)
	if status != http.StatusBadGateway || !strings.Contains(said, "goes on from there") || strings.Contains(said, "secret") {
		t.Errorf("the upload that stopped: %d %q", status, said)
	}
	if got := written(t, c.Mem); got != 2 {
		t.Fatalf("%d parts were written before it stopped, want 2", got)
	}
	n := New(c, app, chain.Address{0xa}, nil)
	if status, said := blobServer(t, n)("POST", "", blob); status != http.StatusOK {
		t.Errorf("given again: %d %q", status, said)
	}
	if got := written(t, c.Mem); got != 3 {
		t.Errorf("%d entries in all, want 3: one more", got)
	}
	hasBlob(t, c.Mem, n, blob)
}

// An account that writes a blob in the middle of the upload of another one
// does not disturb it. The same account does: that upload is told so.
func TestTwoBlobsAtOnce(t *testing.T) {
	for _, c := range []struct {
		name   string
		other  chain.Address
		status int
	}{
		{"of two accounts", chain.Address{0xb}, http.StatusOK},
		{"of one account", chain.Address{0xa}, http.StatusConflict},
	} {
		t.Run(c.name, func(t *testing.T) {
			mem := &chain.Mem{}
			other := New(mem, app, c.other, nil)
			n := New(&cutIn{Mem: mem, at: 2, then: func() error {
				_, err := other.PutBlob(t.Context(), codeOf('b'))
				return err
			}}, app, chain.Address{0xa}, nil)
			if status, said := blobServer(t, n)("POST", "", codeOf('a')); status != c.status {
				t.Errorf("%d %q, want %d", status, said, c.status)
			}
			hasBlob(t, mem, n, codeOf('b'))
			if c.status == http.StatusOK {
				hasBlob(t, mem, n, codeOf('a'))
			}
		})
	}
}

// A node writes one large blob after the other, so two at once do not drop each
// other's parts.
func TestANodeWritesOneBlobAfterTheOther(t *testing.T) {
	mem := &chain.Mem{}
	n := New(slowChain{mem, 10 * time.Millisecond}, app, chain.Address{0xa}, nil)
	ended := make(chan error, 2)
	for _, b := range []byte("ab") {
		go func() {
			_, err := n.PutBlob(t.Context(), codeOf(b))
			ended <- err
		}()
	}
	for range 2 {
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}
	if got := written(t, mem); got != 6 {
		t.Errorf("%d entries, want 6: three for each blob", got)
	}
	hasBlob(t, mem, n, codeOf('a'))
	hasBlob(t, mem, n, codeOf('b'))
}

// Another account that is faster with the same blob saves this one the rest.
func TestABlobThatCameFromAnotherAccount(t *testing.T) {
	mem := &chain.Mem{}
	blob := codeOf('a')
	other := New(mem, app, chain.Address{0xb}, nil)
	n := New(&cutIn{Mem: mem, at: 2, then: func() error {
		_, err := other.PutBlob(t.Context(), blob)
		return err
	}}, app, chain.Address{0xa}, nil)
	if _, err := n.PutBlob(t.Context(), blob); err != nil {
		t.Fatal(err)
	}
	if got := written(t, mem); got != 5 {
		t.Errorf("%d entries, want 5: three of the other account, and two before this one saw them", got)
	}
	hasBlob(t, mem, n, blob)
}

// An upload goes on when who asked for it goes away.
func TestABlobOutlivesWhoAskedForIt(t *testing.T) {
	mem := &chain.Mem{}
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	n := New(slowChain{&cutIn{Mem: mem, at: 2, then: func() error { leave(); return nil }}, 10 * time.Millisecond}, app, chain.Address{0xa}, nil)
	if _, err := n.PutBlob(ctx, codeOf('a')); err != nil {
		t.Error(err)
	}
	hasBlob(t, mem, n, codeOf('a'))
}
