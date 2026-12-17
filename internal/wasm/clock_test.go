package wasm

import (
	"context"
	"runtime"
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

// deep is an app whose function calls itself 2,500,000 times:
//
//	(func (export "serv_call") (call 1 (i32.const 2500000)))
//	(func (param i32) (loop (br_if 0 (i32.const 0)))
//	  (if (i32.eqz (local.get 0)) (then (return)))
//	  (call 1 (i32.sub (local.get 0) (i32.const 1))) (drop (local.get 0)))
var deep = []byte("\x00asm\x01\x00\x00\x00" +
	"\x01\x08\x02\x60\x00\x00\x60\x01\x7f\x00" +
	"\x03\x03\x02\x00\x01" +
	"\x05\x03\x01\x00\x01" +
	"\x07\x16\x02\x06memory\x02\x00\x09serv_call\x00\x00" +
	"\x0a\x26\x02" +
	"\x09\x00\x41\xa0\xcb\x98\x01\x10\x01\x0b" +
	"\x1a\x00\x03\x40\x41\x00\x0d\x00\x0b\x20\x00\x45\x04\x40\x0f\x0b\x20\x00\x41\x01\x6b\x10\x01\x20\x00\x1a\x0b")

// How deep an entry may call is part of its outcome: what ends questions by
// the clock must not change it.
func TestTheClockOfQuestionsLeavesEntriesAlone(t *testing.T) {
	if runtime.GOARCH != "arm64" {
		t.Skip("the depth is measured on arm64")
	}
	rt, err := New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close(context.Background()) }()
	if _, err := rt.Run([32]byte{2}, deep, state.Request{}, nil); err != nil {
		t.Errorf("an entry that was fine before: %.80v", err)
	}
}
