package main

import (
	"bytes"
	"strings"
	"testing"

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
