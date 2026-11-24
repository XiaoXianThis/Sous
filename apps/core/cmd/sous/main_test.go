package main

import (
	"strings"
	"testing"
)

func TestRetiredCommandsAreNotAvailable(t *testing.T) {
	for _, cmd := range []string{"pair", "unpair", "daemon", "brain", "trust", "service", "agents", "status", "note", "chat", "mcp"} {
		t.Run(cmd, func(t *testing.T) {
			if err := run([]string{cmd}); err == nil || !strings.Contains(err.Error(), `unknown command "`+cmd+`"`) {
				t.Fatalf("retired command returned %v", err)
			}
		})
	}
	if err := runHub([]string{"--agent", "legacy"}); err == nil || !strings.Contains(err.Error(), `unknown agent "legacy"`) {
		t.Fatalf("retired supervisor returned %v", err)
	}
}
