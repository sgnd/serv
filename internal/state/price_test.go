package state

import "testing"

// What a program pays for a statement of SQL is a fixed number of steps: the
// work of opening the database is in its size. The numbers are written out
// here, so a change of a price shows as a change of this test.
func TestSQLPriceIsWhatProgramsPay(t *testing.T) {
	for _, c := range []struct {
		name               string
		size, work, answer uint64
		want               uint64
	}{
		{"nothing at all", 0, 0, 0, 200_000},
		{"a small database and a short answer, the bytes of a step cut off", 1615, 0, 13, 200_000 + 100 + 4*13},
		{"work, a large database and a large answer", 1 << 20, 40, 4096, 200_000 + 65_536 + 40*1500 + 4*4096},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := SQLPrice(c.size, c.work, c.answer); got != c.want {
				t.Errorf("SQLPrice(%d, %d, %d) = %d, want %d", c.size, c.work, c.answer, got, c.want)
			}
		})
	}
}

// The limit of a request and the price of a look at a stored value are the
// same for every runtime, and a node that has others comes to another state.
func TestTheFixedPrices(t *testing.T) {
	if MaxRequestSteps != 500_000_000 {
		t.Errorf("a request may take %d steps", uint64(MaxRequestSteps))
	}
	if ValueSteps != 300 {
		t.Errorf("a look at a stored value costs %d steps", uint64(ValueSteps))
	}
	if KeySteps != 50 {
		t.Errorf("a key a listing looks at costs %d steps", uint64(KeySteps))
	}
	if got := HashSteps(4003); got != 1000 {
		t.Errorf("the hash of 4003 bytes costs %d steps", got)
	}
	if got := WriteSteps(4001); got != 4*300+1000 {
		t.Errorf("a write of 4001 bytes costs %d steps", got)
	}
}
