package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// by applies an entry that account sent at the second now.
func by(m *Machine, account byte, now uint64, data []byte) (Result, error) {
	return m.Apply(chain.Entry{Time: now, Sender: sentBy(account), Data: data})
}

// sentBy is the account whose bytes are all b.
func sentBy(b byte) (a chain.Address) {
	copy(a[:], bytes.Repeat([]byte{b}, len(a)))
	return a
}

// must is by for an entry that is taken.
func must(t *testing.T, m *Machine, account byte, now uint64, data []byte) Result {
	t.Helper()
	res, err := by(m, account, now, data)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// holding is a machine that has these blobs and nothing else.
func holding(t *testing.T, blobs ...[]byte) *Machine {
	t.Helper()
	m := &Machine{}
	o := callOn(m, 1)
	for _, b := range blobs {
		if _, err := o.BlobPut(b); err != nil {
			t.Fatal(err)
		}
	}
	o.commit()
	return m
}

// A blob is there from its last part on, whole, and nothing of the parts is
// left: the state is the one in which it was kept at once.
func TestABlobInParts(t *testing.T) {
	for _, size := range []int{MaxValue + 1, 2 * MaxValue, 2*MaxValue + 1, MaxBlob} {
		blob := bytes.Repeat([]byte("0123456789abcde"), size/15+1)[:size]
		sum := sha256.Sum256(blob)
		m := &Machine{}
		entries := EncodeBlob(blob)
		if want := (size + MaxValue - 1) / MaxValue; len(entries) != want {
			t.Fatalf("%d bytes are %d entries, want %d", size, len(entries), want)
		}
		for i, e := range entries {
			if m.HasBlob(sum) {
				t.Fatalf("%d bytes: it is there after %d of %d parts", size, i, len(entries))
			}
			res := must(t, m, 1, 1, e)
			if last := i == len(entries)-1; last != bytes.Equal(res.Value, sum[:]) {
				t.Errorf("%d bytes: part %d gives %x", size, i, res.Value)
			}
		}
		if got, ok := m.Blob(sum); !ok || !bytes.Equal(got, blob) {
			t.Errorf("%d bytes: %d are there (%v)", size, len(got), ok)
		}
		if m.Root() != holding(t, blob).Root() {
			t.Errorf("%d bytes: another state than of the blob alone", size)
		}
		if err := whole(m); err != nil {
			t.Error(err)
		}
	}
	if got := EncodeBlob([]byte("small")); len(got) != 1 || !bytes.Equal(got[0], EncodeBlobPut([]byte("small"))) {
		t.Errorf("a small blob is %x", got)
	}
}

// Accounts write at the same time, other blobs and the same one, and one of
// them sends wrong bytes under the hash another is writing. Each blob comes
// whole, and a machine that replays the log has the same state.
func TestAccountsDoNotMixTheirParts(t *testing.T) {
	a, b := codeOf('a'), codeOf('b')
	as, bs := EncodeBlob(a), EncodeBlob(b)
	wrong := EncodeBlobPart(sha256.Sum256(a), uint64(len(a)), 0, []byte("wrong"))
	m, replay := &Machine{}, &Machine{}
	for _, e := range []struct {
		account byte
		data    []byte
	}{
		{1, as[0]}, {2, bs[0]}, {3, wrong}, {4, as[0]}, {1, as[1]}, {3, wrong}, {2, bs[1]}, {4, as[1]}, {1, as[2]}, {2, bs[2]}, {4, as[2]},
	} {
		must(t, m, e.account, 1, e.data)
		must(t, replay, e.account, 1, e.data)
	}
	if m.Root() != replay.Root() {
		t.Error("a replay of the log comes to another state")
	}
	if err := whole(m); err != nil {
		t.Error(err)
	}
	must(t, m, 1, 1+partsKept, nothing) // takes out what account 3 left
	if m.Root() != holding(t, a, b).Root() {
		t.Error("there is something else than the two blobs")
	}
}

// A part follows the last one of its account, or begins a blob. Another one is
// refused and changes nothing, and the upload goes on.
func TestAPartOfABlobGoesWhereItSays(t *testing.T) {
	blob := codeOf('a')
	sum, size := sha256.Sum256(blob), uint64(len(blob))
	parts := EncodeBlob(blob)
	for _, c := range []struct {
		name    string
		account byte
		after   int // parts written before it
		entry   []byte
	}{
		{"nothing was begun", 1, 0, parts[1]},
		{"it skips one", 1, 1, parts[2]},
		{"it comes again", 1, 2, parts[1]},
		{"it is of another blob", 1, 1, EncodeBlobPart(sha256.Sum256(nil), size, MaxValue, blob[:MaxValue])},
		{"it is of another account", 2, 1, parts[1]},
		{"it leaves a gap of a byte", 1, 1, EncodeBlobPart(sum, size, MaxValue+1, []byte("a"))},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &Machine{}
			for _, e := range parts[:c.after] {
				must(t, m, 1, 1, e)
			}
			before := m.Root()
			if _, err := by(m, c.account, 1, c.entry); !errors.Is(err, ErrOtherUpload) {
				t.Errorf("%v, want ErrOtherUpload", err)
			}
			if m.Root() != before {
				t.Error("it changed the state")
			}
			for _, e := range parts[c.after:] {
				must(t, m, 1, 1, e)
			}
			if !m.HasBlob(sum) {
				t.Error("the blob is not there in the end")
			}
		})
	}
}

// A blob that an account begins drops the parts it left of another.
func TestAnAccountHasOneBlobInParts(t *testing.T) {
	m := &Machine{}
	a, b := EncodeBlob(codeOf('a')), EncodeBlob(codeOf('b'))
	for _, e := range [][]byte{a[0], a[1], b[0]} {
		must(t, m, 1, 1, e)
	}
	if m.data.len != 2 {
		t.Errorf("%d values are there, want 2: one part, and what is known of it", m.data.len)
	}
	if _, err := by(m, 1, 1, a[2]); !errors.Is(err, ErrOtherUpload) {
		t.Errorf("a part of the blob before: %v", err)
	}
	must(t, m, 1, 1, b[1])
	must(t, m, 1, 1, b[2])
	if m.Root() != holding(t, codeOf('b')).Root() {
		t.Error("there is something else than the second blob")
	}
}

// Parts are kept for a day after the last one that came. From that second on
// none follows them, and the next entry takes them out.
func TestPartsOfABlobRunOut(t *testing.T) {
	const day = 86_400
	blob := codeOf('a')
	parts := EncodeBlob(blob)
	m := &Machine{}
	must(t, m, 1, 100, parts[0])
	must(t, m, 1, 200, parts[1])
	full := m.Root()
	must(t, m, 2, 200+day-1, nothing)
	if m.Root() != full || m.BlobPartsOf(sentBy(1), blob, 200+day-1) != 2 {
		t.Error("they are gone a second early")
	}
	if n := m.BlobPartsOf(sentBy(1), blob, 200+day); n != 0 {
		t.Errorf("%d parts are said to be there when they ran out", n)
	}
	if _, err := by(m, 1, 200+day, parts[2]); !errors.Is(err, ErrOtherUpload) {
		t.Errorf("a part that comes too late: %v", err)
	}
	if m.Root() != full {
		t.Error("an entry that was refused took them out")
	}
	must(t, m, 2, 200+day, nothing)
	if m.Root() != (&Machine{}).Root() {
		t.Error("something of them is left")
	}
	if err := whole(m); err != nil {
		t.Error(err)
	}
}

// Parts that are not the data of the hash they name are no blob, and go.
func TestPartsOfAnotherHash(t *testing.T) {
	m := &Machine{}
	sum := sha256.Sum256([]byte("xy"))
	must(t, m, 1, 1, EncodeBlobPart(sum, 2, 0, []byte("x")))
	if _, err := by(m, 1, 1, EncodeBlobPart(sum, 2, 1, []byte("z"))); !errors.Is(err, ErrBadBlob) {
		t.Errorf("%v, want ErrBadBlob", err)
	}
	if m.Root() != (&Machine{}).Root() {
		t.Error("something of them is left")
	}
	if err := whole(m); err != nil {
		t.Error(err)
	}
}

// An upload goes on after the parts that are there, when they are those of the
// same account and the same data.
func TestWhereABlobGoesOn(t *testing.T) {
	blob := codeOf('a')
	sum, size := sha256.Sum256(blob), uint64(len(blob))
	parts := EncodeBlob(blob)
	for _, c := range []struct {
		name    string
		written [][]byte
		account byte
		want    int
	}{
		{"nothing is there", nil, 1, 0},
		{"two parts", parts[:2], 1, 2},
		{"parts of another account", parts[:2], 2, 0},
		{"parts of another blob", EncodeBlob(codeOf('b'))[:2], 1, 0},
		{"other bytes under the hash", [][]byte{EncodeBlobPart(sum, size, 0, make([]byte, MaxValue))}, 1, 0},
		{"parts cut in another way", [][]byte{EncodeBlobPart(sum, size, 0, blob[:10])}, 1, 0},
		{"all of it, said to be longer", [][]byte{parts[0], parts[1], EncodeBlobPart(sum, size+1, 2*MaxValue, blob[2*MaxValue:])}, 1, 0},
	} {
		m := &Machine{}
		for _, e := range c.written {
			must(t, m, 1, 1, e)
		}
		n := m.BlobPartsOf(sentBy(c.account), blob, 1)
		if n != c.want {
			t.Errorf("%s: %d entries are left out, want %d", c.name, n, c.want)
		}
		for _, e := range parts[n:] {
			must(t, m, c.account, 1, e)
		}
		if !m.HasBlob(sum) {
			t.Errorf("%s: the blob is not there in the end", c.name)
		}
	}
}

// The form of a blob in parts is a rule of the log: when this value changes,
// nodes of the version before do not agree with those of this one. Account
// 0x0a.. wrote the first part of 49,153 times "x", and account 0x0b.. all of
// 100,000 times "y".
func TestOneStateOfBlobsInParts(t *testing.T) {
	m := &Machine{}
	must(t, m, 0x0a, 1_700_000_000, EncodeBlob(bytes.Repeat([]byte("x"), 49_153))[0])
	for _, e := range EncodeBlob(bytes.Repeat([]byte("y"), 100_000)) {
		must(t, m, 0x0b, 1_700_000_000, e)
	}
	// Worked out apart from this code, by a script that hashes the stored form.
	const want = "49a9478e0b5be754dfe878d320d36f8d7f2b75905af9ffc2168b6502a64cc707"
	root := m.Root()
	if got := hex.EncodeToString(root[:]); got != want {
		t.Errorf("the state is %s, want %s", got, want)
	}
}
