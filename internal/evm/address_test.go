package evm

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// whole is the address of srv with every part an address can have.
func whole(srv *httptest.Server, path string) string {
	return strings.Replace(srv.URL, "http://", "http://some-user:some-word@", 1) + path + "?some-query=1#some-fragment"
}

// named checks that err names a node of the chain by origin alone. Every
// other part of an address in these tests begins with "some-".
func named(t *testing.T, err error, origin string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), `"`+origin+`"`) || strings.Contains(err.Error(), "some-") {
		t.Errorf("error %v; want one that names %s and no other part of the address", err, origin)
	}
}

// Messages name a node of the chain by scheme, host and port, and callers
// still find the reason in the error.
func TestMessagesNameTheHostOfANode(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	dial := func(ctx context.Context, address string) error {
		_, err := Dial(ctx, address, "", chain.Address{})
		return err
	}

	t.Run("no answer", func(t *testing.T) {
		err := dial(t.Context(), whole(gone, "/some-path"))
		named(t, err, gone.URL)
		var refused *net.OpError
		if !errors.As(err, &refused) || refused.Op != "dial" {
			t.Errorf("no net.OpError of a dial in %v", err)
		}
		var failed *url.Error
		if !errors.As(err, &failed) || failed.Op != "Post" {
			t.Errorf("no url.Error of a Post in %v", err)
		}
	})
	t.Run("given up", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := dial(ctx, whole(gone, "/some-path"))
		named(t, err, gone.URL)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("no context.Canceled in %v", err)
		}
	})
	t.Run("a node to agree with", func(t *testing.T) {
		c, err := Dial(t.Context(), (&chainNode{}).url(t), "", chain.Address{})
		if err != nil {
			t.Fatal(err)
		}
		named(t, c.Agree(t.Context(), whole(gone, "/some-path")), gone.URL)
	})

	// sends is a node that sends every question on to location.
	sends := func(t *testing.T, location string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	t.Run("sent on to a node that does not answer", func(t *testing.T) {
		named(t, dial(t.Context(), whole(sends(t, whole(gone, "/some-other")), "/some-path")), gone.URL)
	})
	t.Run("sent on to no address", func(t *testing.T) {
		srv := sends(t, "/some-other/%zz")
		named(t, dial(t.Context(), whole(srv, "/some-path")), srv.URL)
	})
	t.Run("sent on without end", func(t *testing.T) {
		named(t, dial(t.Context(), whole(sends(t, "/some-other"), "/some-path")), "a node of the chain")
	})
	t.Run("sent on to a node that answers", func(t *testing.T) {
		if err := dial(t.Context(), whole(sends(t, (&chainNode{}).url(t)), "/some-path")); err != nil {
			t.Error(err)
		}
	})
}

// What is no address of a node is refused, and not repeated.
func TestAnAddressThatIsNone(t *testing.T) {
	for _, address := range []string{
		"some-host/some-path",
		"/some-path",
		"http:///some-path",
		"ftp://some-host/some-path",
		"some-user:some-word@some-host/some-path",
		"http://some-user:some/word@some-host",
		"http://some-host/some-path%zz",
		"http://some-host/some-path\n",
		"http://some host/",
	} {
		_, err := Dial(t.Context(), address, "", chain.Address{})
		if !errors.Is(err, errNoAddress) || strings.Contains(err.Error(), "some") {
			t.Errorf("%q: %v, want it refused and not repeated", address, err)
		}
	}
}
