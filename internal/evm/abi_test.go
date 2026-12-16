package evm

import (
	"encoding/hex"
	"testing"
)

// The expected bytes are the example of the Solidity ABI specification for
// sam(bytes,bool,uint256[]) reshaped to types this package has: a string,
// a bool and a bytes32[].
func TestEncode(t *testing.T) {
	got := hex.EncodeToString(Encode(String("dave"), Word([]byte{1}), Bytes32Array([][32]byte{{31: 1}, {31: 2}})))
	want := "" +
		"0000000000000000000000000000000000000000000000000000000000000060" +
		"0000000000000000000000000000000000000000000000000000000000000001" +
		"00000000000000000000000000000000000000000000000000000000000000a0" +
		"0000000000000000000000000000000000000000000000000000000000000004" +
		"6461766500000000000000000000000000000000000000000000000000000000" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"0000000000000000000000000000000000000000000000000000000000000001" +
		"0000000000000000000000000000000000000000000000000000000000000002"
	if got != want {
		t.Errorf("Encode:\n got %s\nwant %s", got, want)
	}
	if sel := hex.EncodeToString(CallData("transfer(address,uint256)")); sel != "a9059cbb" {
		t.Errorf("selector of transfer = %s, want a9059cbb", sel)
	}
}

func TestDataRefusesLies(t *testing.T) {
	d := Data(Encode(String("hello")))
	if b, err := d.BytesAt(32); err != nil || string(b) != "hello" {
		t.Fatalf("BytesAt = %q, %v", b, err)
	}
	cases := map[string]func() error{
		"offset past the end": func() error { _, err := d.Uint(uint64(len(d))); return err },
		"huge offset":         func() error { _, err := d.BytesAt(^uint64(0) - 8); return err },
		"length past the end": func() error {
			lie := Data(append(word(1000), 'x'))
			_, err := lie.BytesAt(0)
			return err
		},
		"number too large": func() error {
			lie := make(Data, 32)
			lie[0] = 1
			_, err := lie.Uint(0)
			return err
		},
	}
	for name, run := range cases {
		if run() == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestParseArg(t *testing.T) {
	for _, c := range []struct{ typ, text string }{
		{"uint256", "-1"}, {"uint256", "abc"}, {"bool", "yes"}, {"address", "0x12"}, {"bytes", "00"},
	} {
		if _, err := ParseArg(c.typ, c.text); err == nil {
			t.Errorf("ParseArg(%s, %q): no error", c.typ, c.text)
		}
	}
}
