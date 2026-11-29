package localrun

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

// Test-only ACP witness on the actual stdio stream. Stop at the matching
// response frame, not a callback snapshot taken after an RPC returns.
type reworkReplayPeer struct {
	in   *bufio.Scanner
	out  *json.Encoder
	next int
}

type reworkReplayEntry struct{ Session, Kind, Text string }

func newReworkReplayPeer(w io.ReadWriter) *reworkReplayPeer {
	scan := bufio.NewScanner(w)
	scan.Buffer(make([]byte, 4096), 2<<20)
	return &reworkReplayPeer{in: scan, out: json.NewEncoder(w)}
}

func (p *reworkReplayPeer) call(method string, params any, result any) ([]reworkReplayEntry, error) {
	p.next++
	if err := p.out.Encode(map[string]any{"jsonrpc": "2.0", "id": p.next, "method": method, "params": params}); err != nil {
		return nil, err
	}
	var entries []reworkReplayEntry
	for frames := 0; frames < 2048 && p.in.Scan(); frames++ {
		var f struct {
			JSONRPC string
			ID      *int
			Method  string
			Error   json.RawMessage
			Result  json.RawMessage
			Params  struct {
				SessionID string
				Update    struct {
					Kind    string `json:"sessionUpdate"`
					Content struct{ Type, Text string }
				}
			}
		}
		if err := json.Unmarshal(p.in.Bytes(), &f); err != nil || f.JSONRPC != "2.0" {
			return nil, errors.New("invalid ACP frame")
		}
		if f.ID != nil {
			if *f.ID != p.next || f.Method != "" || len(f.Error) != 0 || len(f.Result) == 0 || string(f.Result) == "null" {
				return nil, fmt.Errorf("unexpected ACP response or peer request during %s", method)
			}
			if result != nil {
				if err := json.Unmarshal(f.Result, result); err != nil {
					return nil, err
				}
			}
			return entries, nil
		}
		u := f.Params.Update
		if f.Method == "session/update" && (u.Kind == "user_message_chunk" || u.Kind == "agent_message_chunk") {
			if u.Content.Type != "text" || f.Params.SessionID == "" {
				return nil, errors.New("canary requires text history with a session ID")
			}
			n := len(entries)
			if n > 0 && entries[n-1].Kind == u.Kind && entries[n-1].Session == f.Params.SessionID {
				entries[n-1].Text += u.Content.Text
			} else {
				entries = append(entries, reworkReplayEntry{f.Params.SessionID, u.Kind, u.Content.Text})
			}
		}
	}
	return nil, errors.Join(fmt.Errorf("no matching ACP %s reply within frame limit", method), p.in.Err())
}

func (p *reworkReplayPeer) load(session, cwd string, want []reworkReplayEntry) error {
	got, err := p.call("session/load", map[string]any{"sessionId": session, "cwd": cwd, "mcpServers": []any{}}, nil)
	if err != nil {
		return err
	}
	if len(want) != 2 || want[0].Session != session || want[1].Session != session ||
		want[0].Kind != "user_message_chunk" || want[1].Kind != "agent_message_chunk" || want[0].Text == "" || want[1].Text == "" || !slices.Equal(got, want) {
		return errors.New("session/load did not replay the original ordered text history before its response")
	}
	return nil
}

func TestReworkACPReplayWitness(t *testing.T) {
	const user = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"original","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"unique request"}}}}` + "\n"
	const reply = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"original","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"observed reply"}}}}` + "\n"
	const ack = `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"
	const echo = `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"original"}}` + "\n"
	splitReply := strings.Replace(reply, "observed reply", "observed ", 1) + strings.Replace(reply, "observed reply", "reply", 1)
	want := []reworkReplayEntry{{"original", "user_message_chunk", "unique request"}, {"original", "agent_message_chunk", "observed reply"}}
	for _, tc := range []struct {
		name, frames string
		accept       bool
	}{
		{"ordered", user + reply + ack, true}, {"split-chunks", user + splitReply + ack, true},
		{"same-id-only", echo, false}, {"late", ack + user + reply, false},
		{"reversed", reply + user + ack, false}, {"other-session", user + strings.Replace(reply, "original", "other", 1) + ack, false},
		{"different-text", user + strings.Replace(reply, "observed reply", "fabricated reply", 1) + ack, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent strings.Builder
			wire := struct {
				io.Reader
				io.Writer
			}{strings.NewReader(tc.frames), &sent}
			err := newReworkReplayPeer(wire).load("original", "/test-work", want)
			if (err == nil) != tc.accept {
				t.Fatalf("accept=%v: %v", tc.accept, err)
			}
			var request struct {
				Method string
				Params map[string]json.RawMessage
			}
			if err := json.Unmarshal([]byte(sent.String()), &request); err != nil || request.Method != "session/load" || len(request.Params) != 3 || string(request.Params["sessionId"]) != `"original"` || string(request.Params["cwd"]) != `"/test-work"` || string(request.Params["mcpServers"]) != `[]` {
				t.Fatalf("not one exact load of the original session: %s (%v)", sent.String(), err)
			}
		})
	}
}
