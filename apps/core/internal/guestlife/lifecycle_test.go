package guestlife

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

func TestSealSerializesWithStart(t *testing.T) {
	g := &Gate{}
	const n = 8
	start := make(chan struct{})
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			c := g.Command(t.Context(), os.Args[0], "-test.run=^$")
			<-start
			if err := c.Start(); err != nil {
				errs <- err
				return
			}
			_ = c.Wait()
			errs <- nil
		})
	}
	// Guarantee one admitted child is still registered while shutdown
	// races the remaining starts, whatever order the scheduler picks.
	admitted := g.Command(t.Context(), os.Args[0], "-test.run=^$")
	if err := admitted.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() { _ = admitted.Wait(); close(reaped) }()
	close(start)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := g.stopRunners(ctx); err != nil {
		t.Fatal(err)
	}
	<-reaped
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, errClosing) {
			t.Fatal(err)
		}
	}
	if err := g.Command(ctx, os.Args[0]).Start(); !errors.Is(err, errClosing) {
		t.Fatalf("late start: %v", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.children) != 0 {
		t.Fatal("runner not reaped")
	}
}

type fakeInventory struct {
	scans    int
	live     map[identity]bool
	signals  map[identity][]bool
	stubborn identity
	late     identity
}

func (f *fakeInventory) scan(context.Context) ([]identity, error) {
	f.scans++
	if f.scans == 2 && f.late.pid != 0 {
		f.live[f.late] = true
	}
	var found []identity
	for id, visible := range f.live {
		if visible {
			found = append(found, id)
		}
	}
	return found, nil
}
func (f *fakeInventory) alive(id identity) (bool, error) { _, ok := f.live[id]; return ok, nil }
func (f *fakeInventory) signal(id identity, force bool) error {
	if _, ok := f.live[id]; !ok {
		return errors.New("signaled a stale identity")
	}
	f.signals[id] = append(f.signals[id], force)
	if id != f.stubborn || force {
		delete(f.live, id)
	} else {
		f.live[id] = false
	} // closes its FD, but remains alive
	return nil
}
func TestSweepGraceEscalationAndLateMachine(t *testing.T) {
	a, b, c := identity{11, 1, 0}, identity{12, 1, 0}, identity{13, 1, 0}
	f := &fakeInventory{live: map[identity]bool{a: true, b: true}, signals: map[identity][]bool{}, stubborn: b, late: c}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	repaired, err := sweep(ctx, f, 20*time.Millisecond, time.Millisecond)
	if err != nil || repaired != 3 {
		t.Fatalf("sweep: %d %v", repaired, err)
	}
	for _, id := range []identity{a, b, c} {
		signals := f.signals[id]
		if len(signals) == 0 || signals[0] || (id == b && (len(signals) != 2 || !signals[1])) || (id != b && len(signals) != 1) {
			t.Fatalf("wrong signal sequence: %v", signals)
		}
	}
}
