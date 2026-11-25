package sousmcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

func TestGuestShimAskDoesNotBlockStdioAndAckFollowsWrite(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	input, requests := io.Pipe()
	replies, output := io.Pipe()
	defer input.Close()
	defer requests.Close()
	defer replies.Close()
	defer output.Close()
	entered := make(chan struct{})
	fetched := make(chan struct{})
	askCancelled := make(chan struct{})
	acked := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- ServeGuest(ctx, input, output, func(ctx context.Context, c guestwork.GuestCall) (GuestToolResult, error) {
			if c.Name == "ask" {
				close(entered)
				<-ctx.Done()
				close(askCancelled)
				return GuestToolResult{}, ctx.Err()
			}
			close(fetched)
			return GuestToolResult{
				Body: json.RawMessage(`{"message_id":"ok","inbox":[]}`), Receipt: "result-marker",
				Written: func() { close(acked) },
			}, nil
		})
	}()
	send := func(line string) {
		t.Helper()
		if _, err := io.WriteString(requests, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	recv := bufio.NewReader(replies)
	read := func() string {
		t.Helper()
		c := make(chan string, 1)
		go func() { s, _ := recv.ReadString('\n'); c <- s }()
		select {
		case s := <-c:
			return s
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return ""
		}
	}
	await := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if res := read(); !strings.Contains(res, `"name":"report"`) || strings.Contains(res, "ask_supervisor") || !strings.Contains(res, `"name":"inbox"`) {
		t.Fatal(res)
	}
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask","arguments":{"request_id":"ask-one","question":"continue?","wait":true,"deadline":123,"on_expire":"close"}}}`)
	await(entered)
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"report","arguments":{"request_id":"report-one","summary":"test"}}}`)
	await(fetched)
	select {
	case <-acked:
		t.Fatal("acked before stdio write")
	default:
	}
	if res := read(); !strings.Contains(res, `"id":3`) || !strings.Contains(res, `"structuredContent":{"message_id":"ok","inbox":[]}`) ||
		!strings.Contains(res, `"_meta":{"`+GuestReceiptMeta+`":"result-marker"}`) || strings.Count(res, "result-marker") != 1 {
		t.Fatal(res)
	}
	await(acked)
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)
	await(askCancelled)
	send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"report","arguments":{"request_id":"bad","summary":"test","to":"user"}}}`)
	if res := read(); !strings.Contains(res, `"isError":true`) || !strings.Contains(res, `"id":4`) {
		t.Fatal(res)
	}
	requests.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestGuestIPCFencesOldTokenAndAcknowledgesOnlyWithNonce(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	// Unix-domain socket paths are capped at about 104 bytes on macOS.
	home, err := os.MkdirTemp(os.TempDir(), "gm")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	calls, receipts := make(chan struct{}, 3), make(chan struct{}, 3)
	invoke := func(context.Context, guestwork.GuestCall) (GuestToolResult, error) {
		calls <- struct{}{}
		return GuestToolResult{
			Body: json.RawMessage(`{"items":[],"has_more":false}`), Receipt: "result-marker",
			Written: func() { receipts <- struct{}{} },
		}, nil
	}
	old, err := ListenGuestIPC(ctx, home, invoke)
	if err != nil {
		t.Fatal(err)
	}
	old.Close()
	current, err := ListenGuestIPC(ctx, home, invoke)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	if old.Token == current.Token {
		t.Fatal("connection reused old token")
	}
	v := guestwork.GuestCall{Name: "inbox", Args: json.RawMessage(`{"request_id":"inbox-one"}`)}
	if _, err := GuestIPCClient(current.Path, old.Token)(ctx, v); err == nil {
		t.Fatal("old token accepted")
	}
	select {
	case <-calls:
		t.Fatal("unauthorized IPC reached driver")
	default:
	}
	rejectAck := func(ack func(guestIPCResult) string) string {
		t.Helper()
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", current.Path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		deadline, _ := ctx.Deadline()
		_ = conn.SetDeadline(deadline)
		if err := guestwork.Encode(conn, guestIPCRequest{Token: current.Token, Call: v}); err != nil {
			t.Fatal(err)
		}
		var reply guestIPCResult
		in := bufio.NewReader(conn)
		if err := readGuestIPC(in, &reply); err != nil || reply.Receipt != "result-marker" || len(reply.Nonce) != 64 {
			t.Fatalf("IPC result marker and challenge: %+v %v", reply, err)
		}
		if err := guestwork.Encode(conn, guestIPCAck{Nonce: ack(reply)}); err != nil {
			t.Fatal(err)
		}
		if _, err := in.ReadByte(); err != io.EOF {
			t.Fatalf("IPC did not close after wrong nonce: %v", err)
		}
		select {
		case <-receipts:
			t.Fatal("wrong nonce confirmed result write")
		default:
		}
		return reply.Nonce
	}
	prior := rejectAck(func(reply guestIPCResult) string { return reply.Receipt })
	rejectAck(func(guestIPCResult) string { return prior })
	res, err := GuestIPCClient(current.Path, current.Token)(ctx, v)
	if err != nil || string(res.Body) != `{"items":[],"has_more":false}` || res.Receipt != "result-marker" || res.Written == nil {
		t.Fatalf("valid call: %s %v", res.Body, err)
	}
	select {
	case <-receipts:
		t.Fatal("stdio confirmation without matching nonce")
	default:
	}
	res.Written()
	select {
	case <-receipts:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
