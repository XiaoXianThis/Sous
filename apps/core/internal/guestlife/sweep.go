package guestlife

import (
	"context"
	"errors"
	"time"
)

type identity struct {
	pid             int
	seconds, micros int64
}

type inventory interface {
	scan(context.Context) ([]identity, error)
	alive(identity) (bool, error)
	signal(identity, bool) error
}

// Each machine gets one TERM; all share a deadline. Revalidate the kernel
// identity before every signal, including escalation. PID alone is not proof.
func sweep(ctx context.Context, inv inventory, grace, interval time.Duration) (int, error) {
	termUntil := time.Now().Add(grace)
	if d, ok := ctx.Deadline(); ok && d.Before(termUntil.Add(time.Second)) {
		termUntil = d.Add(-time.Second)
	}
	seen := map[identity]bool{}
	stopped := 0
	var errs error
	empty := 0
	for {
		live, err := inv.scan(ctx)
		if err != nil {
			return stopped, errors.Join(errs, err)
		}
		running := make(map[identity]bool, len(live))
		for _, id := range live {
			running[id] = true
		}
		// A stopping machine may close its scoped file descriptors before
		// exiting. Keep waiting for the originally verified kernel identity.
		for id := range seen {
			if running[id] {
				continue
			}
			alive, err := inv.alive(id)
			if err != nil {
				return stopped, errors.Join(errs, err)
			}
			if alive {
				live = append(live, id)
			} else {
				delete(seen, id)
			}
		}
		if len(live) == 0 {
			empty++
			if empty == 5 {
				return stopped, errs
			}
		} else {
			empty = 0
		}
		for _, id := range live {
			killed, known := seen[id]
			if !known {
				errs = errors.Join(errs, inv.signal(id, false))
				seen[id] = false
				stopped++
			} else if !killed && !time.Now().Before(termUntil) {
				errs = errors.Join(errs, inv.signal(id, true))
				seen[id] = true
			}
		}
		select {
		case <-ctx.Done():
			return stopped, errors.Join(errs, errors.New("local Guest exit not confirmed"))
		case <-time.After(interval):
		}
	}
}
