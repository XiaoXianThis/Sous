package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
)

func TestAgentQuotaControlKeepsExactReceiptAndNextLease(t *testing.T) {
	binding := localrun.AgentQuotaBinding{TaskID: "task", AgentID: "agent", LeaseID: "first", RuntimeEpoch: 2, SessionIncarnation: 3}
	receipt := localrun.AgentQuotaReceipt{AgentQuotaBinding: binding, ID: "pause-one", Seq: 1}
	next := binding
	next.LeaseID = "second"
	newReceipt := localrun.AgentQuotaReceipt{AgentQuotaBinding: next, ID: "pause-two", Seq: 2}
	q, server, ctx := agentQuotaTestConn(t, binding)
	done := make(chan error, 1)
	go func() {
		scan := bufio.NewScanner(server)
		for _, frame := range []struct {
			want  localrun.AgentQuotaRequest
			reply localrun.AgentQuotaReply
		}{
			{localrun.AgentQuotaRequest{Action: "quiesce", Binding: &binding}, localrun.AgentQuotaReply{Receipt: &receipt}},
			{localrun.AgentQuotaRequest{Action: "continue", Receipt: &receipt, NextLeaseID: next.LeaseID}, localrun.AgentQuotaReply{}},
			{localrun.AgentQuotaRequest{Action: "quiesce", Binding: &next}, localrun.AgentQuotaReply{Receipt: &newReceipt}},
		} {
			if !scan.Scan() {
				done <- errors.Join(io.ErrUnexpectedEOF, scan.Err())
				return
			}
			var got localrun.AgentQuotaRequest
			if err := guestwork.StrictObject(scan.Bytes(), &got); err != nil || got.Version != localrun.AgentQuotaProtocol ||
				got.Action != frame.want.Action || got.NextLeaseID != frame.want.NextLeaseID ||
				!sameQuotaValue(got.Binding, frame.want.Binding) || !sameQuotaValue(got.Receipt, frame.want.Receipt) {
				done <- fmt.Errorf("unexpected quota request: %s (%v)", scan.Bytes(), err)
				return
			}
			frame.reply.Version = localrun.AgentQuotaProtocol
			if err := json.NewEncoder(server).Encode(frame.reply); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	got, err := q.quiesce(ctx, binding)
	if err != nil || got != receipt {
		t.Fatalf("wrong pause receipt: %+v (%v)", got, err)
	}
	if err := q.resume(ctx, got, next.LeaseID, sendQuotaTestRequest); err != nil {
		t.Fatal(err)
	}
	got, err = q.quiesce(ctx, next)
	if err != nil || got != newReceipt {
		t.Fatalf("new lease did not keep the same session scope: %+v (%v)", got, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAgentQuotaControlPoisonsUnprovenTransition(t *testing.T) {
	binding := localrun.AgentQuotaBinding{TaskID: "task", AgentID: "agent", LeaseID: "lease", RuntimeEpoch: 2, SessionIncarnation: 3}
	for _, tc := range []struct{ name, reply string }{
		{"wrong incarnation", `{"version":1,"receipt":{"binding":{"task_id":"task","agent_id":"agent","lease_id":"lease","runtime_epoch":2,"incarnation":2},"id":"same","seq":1}}`},
		{"no evidence sequence", `{"version":1,"receipt":{"binding":{"task_id":"task","agent_id":"agent","lease_id":"lease","runtime_epoch":2,"incarnation":3},"id":"same","seq":0}}`},
		{"refusal", `{"version":1,"code":"quota_unproven"}`},
		{"duplicate field", `{"version":1,"version":1}`},
		{"oversize", `{"version":1,"code":"` + strings.Repeat("x", agentQuotaLineLimit) + `"}`},
		{"truncated EOF", `{"version":1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, server, ctx := agentQuotaTestConn(t, binding)
			done := make(chan error, 1)
			go func() {
				scan := bufio.NewScanner(server)
				if !scan.Scan() {
					done <- errors.Join(io.ErrUnexpectedEOF, scan.Err())
					return
				}
				if tc.name == "truncated EOF" {
					_, _ = io.WriteString(server, tc.reply)
					_ = server.Close()
					done <- nil
					return
				}
				_, _ = io.WriteString(server, tc.reply+"\n")
				if scan.Scan() {
					done <- errors.New("unproven transition was retried on wire")
					return
				}
				done <- scan.Err()
			}()
			for range 2 {
				if receipt, err := q.quiesce(ctx, binding); !errors.Is(err, errAgentQuotaUnproven) || receipt.ID != "" {
					t.Fatalf("accepted unproven receipt: %+v (%v)", receipt, err)
				}
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAgentQuotaControlDoesNotRetryLostContinueReply(t *testing.T) {
	binding := localrun.AgentQuotaBinding{TaskID: "task", AgentID: "agent", LeaseID: "old", RuntimeEpoch: 2, SessionIncarnation: 3}
	receipt := localrun.AgentQuotaReceipt{AgentQuotaBinding: binding, ID: "pause", Seq: 1}
	q, server, ctx := agentQuotaTestConn(t, binding)
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		scan := bufio.NewScanner(server)
		if !scan.Scan() {
			done <- errors.Join(io.ErrUnexpectedEOF, scan.Err())
			return
		}
		if err := json.NewEncoder(server).Encode(localrun.AgentQuotaReply{Version: localrun.AgentQuotaProtocol, Receipt: &receipt}); err != nil {
			done <- err
			return
		}
		if !scan.Scan() {
			done <- errors.Join(io.ErrUnexpectedEOF, scan.Err())
			return
		}
		var req localrun.AgentQuotaRequest
		if err := guestwork.StrictObject(scan.Bytes(), &req); err != nil || req.Action != "continue" || req.NextLeaseID != "new" || !sameQuotaValue(req.Receipt, &receipt) {
			done <- fmt.Errorf("unexpected continue request: %s (%v)", scan.Bytes(), err)
			return
		}
		// The original request reached the runner, but the result is unknown.
		done <- server.Close()
	}()
	got, err := q.quiesce(ctx, binding)
	if err != nil || got != receipt {
		t.Fatalf("wrong pause receipt: %+v (%v)", got, err)
	}
	for range 2 {
		if err := q.resume(ctx, receipt, "new", sendQuotaTestRequest); !errors.Is(err, errAgentQuotaUnproven) {
			t.Fatalf("claimed continuation without an observed reply: %v", err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAgentQuotaControlDenialDoesNotSendContinue(t *testing.T) {
	binding := localrun.AgentQuotaBinding{TaskID: "task", AgentID: "agent", LeaseID: "old", RuntimeEpoch: 2, SessionIncarnation: 3}
	receipt := localrun.AgentQuotaReceipt{AgentQuotaBinding: binding, ID: "pause", Seq: 1}
	q, server, ctx := agentQuotaTestConn(t, binding)
	q.paused = receipt
	denied := errors.New("delegation revoked")
	if err := q.resume(ctx, receipt, "new", func(func() error) error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("resume did not honor the effect gate: %v", err)
	}
	if n, err := server.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("effect gate denial must close the socket without writing: read %d (%v)", n, err)
	}
}

func sendQuotaTestRequest(send func() error) error { return send() }

func sameQuotaValue[T comparable](a, b *T) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func agentQuotaTestConn(t *testing.T, binding localrun.AgentQuotaBinding) (*agentQuotaControl, net.Conn, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	t.Cleanup(cancel)
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	deadline, _ := ctx.Deadline()
	if err := server.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	return newAgentQuotaControl(client, binding), server, ctx
}
