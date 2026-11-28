// Package guestlife owns the managed Hub's runner and detached VM lifetime.
package guestlife

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"sync"
	"time"
)

const Budget = 10 * time.Second

var errClosing = errors.New("local Guest runtime is shutting down")

// Gate serializes Start against shutdown. Wait still belongs to the caller.
type Gate struct {
	mu       sync.Mutex
	closing  bool
	children map[*Command]struct{}
}

type Command struct {
	*exec.Cmd
	gate *Gate
	done chan struct{}
}

func (g *Gate) Command(ctx context.Context, path string, args ...string) *Command {
	c := exec.CommandContext(ctx, path, args...)
	c.WaitDelay = time.Second
	return &Command{Cmd: c, gate: g, done: make(chan struct{})}
}

func (c *Command) Start() error {
	g := c.gate
	if g == nil {
		return c.Cmd.Start()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closing {
		return errClosing
	}
	if err := c.Cmd.Start(); err != nil {
		return err
	}
	if g.children == nil {
		g.children = make(map[*Command]struct{})
	}
	g.children[c] = struct{}{}
	return nil
}

func (c *Command) Wait() error {
	err := c.Cmd.Wait()
	if g := c.gate; g != nil {
		g.mu.Lock()
		delete(g.children, c)
		close(c.done)
		g.mu.Unlock()
	}
	return err
}

func (c *Command) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	return c.Wait()
}

func (c *Command) Output() ([]byte, error) {
	if c.Stdout != nil {
		return nil, errors.New("runner stdout already assigned")
	}
	var out bytes.Buffer
	c.Stdout = &out
	if err := c.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Seal makes delayed/background handler starts fail as well as new requests.
func (g *Gate) Seal() {
	g.mu.Lock()
	g.closing = true
	g.mu.Unlock()
}

func (g *Gate) stopRunners(ctx context.Context) error {
	g.Seal()
	g.mu.Lock()
	children := make([]*Command, 0, len(g.children))
	for c := range g.children {
		children = append(children, c)
	}
	g.mu.Unlock()
	for _, c := range children {
		_ = stopRunner(c.Process)
	}
	// Reserve most of the shared budget for detached VMs. A stuck SDK call
	// cannot hold the launch gate open after the runner has been reaped.
	grace := time.NewTimer(time.Second)
	defer grace.Stop()
	waiting := make(chan struct{})
	abandon := make(chan struct{})
	defer close(abandon)
	go func() {
		defer close(waiting)
		for _, c := range children {
			select {
			case <-c.done:
			case <-abandon:
				return
			}
		}
	}()
	select {
	case <-waiting:
		return nil
	case <-grace.C:
	case <-ctx.Done():
	}
	for _, c := range children {
		_ = c.Process.Kill()
	}
	select {
	case <-waiting:
		return nil
	case <-ctx.Done():
		return errors.New("local Guest runners did not exit")
	}
}

// Shutdown fences and reaps launchers before declaring the VM inventory empty.
func (g *Gate) Shutdown(home string, runtimePaths []string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), Budget)
	defer cancel()
	runnerCtx, done := context.WithTimeout(ctx, 3*time.Second)
	err := g.stopRunners(runnerCtx)
	done()
	count, cleanup := reclaim(ctx, home, runtimePaths)
	return count, errors.Join(err, cleanup)
}

func Reclaim(home string, runtimePaths []string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), Budget)
	defer cancel()
	return reclaim(ctx, home, runtimePaths)
}
