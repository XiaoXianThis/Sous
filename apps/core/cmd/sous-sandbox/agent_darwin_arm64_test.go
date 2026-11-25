//go:build cgo

package main

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestTakeAgentPipeEnablesDeadlineOnInheritedFD(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	wire, err := takeAgentPipe(w)
	if err != nil {
		t.Fatal(err)
	}
	defer wire.Close()
	if err = wire.SetWriteDeadline(time.Now().Add(25 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err = wire.Write(make([]byte, 8<<20)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("blocked writer did not hit transport deadline: %v", err)
	}
}
