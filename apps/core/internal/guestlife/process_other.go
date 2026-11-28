//go:build !darwin || !arm64

package guestlife

import (
	"context"
	"os"
)

func stopRunner(p *os.Process) error                         { return p.Kill() }
func reclaim(context.Context, string, []string) (int, error) { return 0, nil }
