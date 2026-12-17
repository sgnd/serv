package wasm

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/state"
)

// forever is (module (memory (export "memory") 1) (func (export "serv_call") (loop (br 0)))).
var forever = []byte("\x00asm\x01\x00\x00\x00" + // version 1
	"\x01\x04\x01\x60\x00\x00" + // a type: nothing to nothing
	"\x03\x02\x01\x00" +
	"\x05\x03\x01\x00\x01" +
	"\x07\x16\x02\x06memory\x02\x00\x09serv_call\x00\x00" +
	"\x0a\x09\x01\x07\x00\x03\x40\x0c\x00\x0b\x0b")

func TestAQuestionEndsByTheClock(t *testing.T) {
	defer func(d time.Duration) { queryTime = d }(queryTime)
	queryTime = 50 * time.Millisecond
	rt, err := New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close(context.Background()) }()
	done := make(chan error, 1)
	go func() { _, err := rt.Run([32]byte{1}, forever, state.Request{Query: true}, nil); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "deadline") {
			t.Errorf("ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a question without an end goes on")
	}
}
