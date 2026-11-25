package sousmcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/version"
)

const GuestReceiptMeta = "cc.wxian.sous/receipt"

// GuestToolResult carries the result and an optional one-use receipt marker.
// Written only acknowledges the local stdout write. It is not ACP evidence.
type GuestToolResult struct {
	Body    json.RawMessage
	Receipt string
	Written func()
}

type GuestCaller func(context.Context, guestwork.GuestCall) (GuestToolResult, error)

// ServeGuest is the isolated Guest shim. It exposes no legacy Node methods.
func ServeGuest(ctx context.Context, in io.Reader, out io.Writer, call GuestCaller) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	var writeMu sync.Mutex
	write := func(m message) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return guestwork.Encode(out, m)
	}
	var mu sync.Mutex
	active := map[string]context.CancelFunc{}
	s := bufio.NewScanner(in)
	s.Buffer(make([]byte, 4096), guestwork.MaxGuestToolArgs+4096)
	for s.Scan() {
		var m message
		if guestwork.StrictObject(s.Bytes(), &m) != nil || m.JSONRPC != "2.0" || m.Method == "" || m.Result != nil || m.Error != nil {
			if err := write(message{JSONRPC: "2.0", Error: &rpcError{Code: -32600, Message: "invalid request"}}); err != nil {
				return err
			}
			continue
		}
		if m.ID == nil {
			if m.Method == "notifications/cancelled" {
				var p struct {
					ID     json.RawMessage `json:"requestId"`
					Reason string          `json:"reason,omitempty"`
					Meta   json.RawMessage `json:"_meta,omitempty"`
				}
				if guestwork.StrictObject(m.Params, &p) == nil {
					mu.Lock()
					stop := active[rpcID(p.ID)]
					mu.Unlock()
					if stop != nil {
						stop()
					}
				}
			}
			continue
		}
		id := rpcID(*m.ID)
		reply := message{JSONRPC: "2.0", ID: m.ID}
		if id == "" {
			reply.Error = &rpcError{Code: -32600, Message: "invalid request ID"}
		} else {
			switch m.Method {
			case "initialize":
				var p struct {
					Protocol     string          `json:"protocolVersion"`
					Capabilities json.RawMessage `json:"capabilities"`
					ClientInfo   json.RawMessage `json:"clientInfo"`
					Meta         json.RawMessage `json:"_meta,omitempty"`
				}
				if guestwork.StrictObject(m.Params, &p) != nil || p.Protocol == "" {
					reply.Error = &rpcError{Code: -32602, Message: "invalid initialize parameters"}
					break
				}
				switch p.Protocol {
				case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
				default:
					p.Protocol = "2025-06-18"
				}
				reply.Result = map[string]any{"protocolVersion": p.Protocol, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "sous-guest", "version": version.Version}}
			case "ping":
				reply.Result = map[string]any{}
			case "tools/list":
				reply.Result = map[string]any{"tools": guestwork.GuestTools()}
			case "tools/call":
				var p struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
					Meta      json.RawMessage `json:"_meta,omitempty"`
				}
				if guestwork.StrictObject(m.Params, &p) != nil {
					reply.Error = &rpcError{Code: -32602, Message: "invalid tool parameters"}
					break
				}
				c := guestwork.GuestCall{Name: p.Name, Args: p.Arguments}
				if c.Validate() != nil {
					reply.Result = toolText("Invalid Sous tool arguments", true)
					break
				}
				mu.Lock()
				if len(active) >= maxGuestCalls || active[id] != nil {
					mu.Unlock()
					reply.Result = toolText("Sous tool window unavailable", true)
					break
				}
				limit := 30 * time.Second
				if c.Name == "ask" {
					limit = guestwork.MaxGuestAskWait + 5*time.Second
				}
				callCtx, stop := context.WithTimeout(ctx, limit)
				active[id] = stop
				mu.Unlock()
				workers.Add(1)
				go func() {
					defer workers.Done()
					defer stop()
					defer func() { mu.Lock(); delete(active, id); mu.Unlock() }()
					res, err := call(callCtx, c)
					if callCtx.Err() != nil {
						return
					}
					ok := err == nil && len(res.Body) <= guestwork.MaxGuestToolResult && json.Valid(res.Body) && len(res.Receipt) <= 128
					if !ok {
						reply.Result = toolText("Sous tool unavailable", true)
					} else {
						value := toolText(string(res.Body), false)
						value["structuredContent"] = res.Body
						if res.Receipt != "" {
							value["_meta"] = map[string]string{GuestReceiptMeta: res.Receipt}
						}
						reply.Result = value
					}
					if e := write(reply); e != nil {
						cancel()
					} else if ok && res.Written != nil {
						res.Written()
					}
				}()
				continue
			default:
				reply.Error = &rpcError{Code: -32601, Message: "method not found"}
			}
		}
		if err := write(reply); err != nil {
			return err
		}
	}
	if err := s.Err(); err != nil {
		return err
	}
	return nil
}

func rpcID(id json.RawMessage) string {
	if len(id) == 0 || len(id) > 256 {
		return ""
	}
	var s string
	if id[0] == '"' && json.Unmarshal(id, &s) == nil {
		return "s:" + s
	}
	var n int64
	if id[0] != 'n' && json.Unmarshal(id, &n) == nil {
		b, _ := json.Marshal(n)
		return "n:" + string(b)
	}
	return ""
}

var errGuestTool = errors.New("Sous Guest tool unavailable")
