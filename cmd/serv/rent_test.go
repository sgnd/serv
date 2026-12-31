package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
)

// serv rent pay says whose app it pays for before any money moves, so that a
// wrong name is seen first. It does not refuse: anybody may pay for any app.
// The chain here fails every call after the one that asks for the owner, so
// nothing is paid, and a line that is there was printed before the payment.
func TestRentPayNamesTheOwner(t *testing.T) {
	t.Setenv("SERV_KEY", accountKey)
	const rent, log = "0x0900000000000000000000000000000000000000", "0x0800000000000000000000000000000000000000"
	args := func(url string) []string {
		return []string{"pay", "-rpc", url, "-rent", rent, "-contract", log, "-app", "shop", "-hours", "1"}
	}

	var out bytes.Buffer
	err := rentCommand(t.Context(), args(fakeChain(t, chain.Address{2})), &out, &out)
	if err == nil {
		t.Fatal("the test chain takes no payment, and one was made")
	}
	for _, want := range []string{`app "shop"`, "belongs to 0x0200000000000000000000000000000000000000", log} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the owner is not told before the payment, %q is missing from %q", want, out.String())
		}
	}

	// An app that is not there has no owner to name, and is refused as before.
	out.Reset()
	err = rentCommand(t.Context(), args(fakeChain(t, chain.Address{})), &out, &out)
	if err == nil || !strings.Contains(err.Error(), `there is no app "shop"`) || strings.Contains(out.String(), "belongs to") {
		t.Errorf("an app that is not there: %v, %q", err, out.String())
	}
}

// What serv rent status says of the paid hours, and of what follows them.
func TestWhatIsSaidOfARent(t *testing.T) {
	const end = 1_700_000_000 // 2023-11-14T22:13:20Z
	for _, c := range []struct {
		until uint64
		now   int64
		want  string
	}{
		{0, end, "rent never paid"},
		{end, end - 1, "rent paid until 2023-11-14T22:13:20Z"},
		{end, end, "rent ran out at 2023-11-14T22:13:20Z; in grace, served until 2023-11-17T22:13:20Z"},
		{end, end + 3*86_400, "rent ran out at 2023-11-14T22:13:20Z; stopped until it is paid, nodes keep their copy until 2023-12-17T22:13:20Z"},
		{end, end + 33*86_400, "rent ran out at 2023-11-14T22:13:20Z; stopped, nodes let go of their copy at 2023-12-17T22:13:20Z; paying brings the app back from the chain"},
	} {
		if got := paidText(c.until, time.Unix(c.now, 0)); got != c.want {
			t.Errorf("paid until %d, now %d: %q, want %q", c.until, c.now, got, c.want)
		}
	}
}
