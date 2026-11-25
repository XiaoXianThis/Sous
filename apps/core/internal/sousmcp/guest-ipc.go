package sousmcp

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

const (
	GuestSocketEnv = "SOUS_GUEST_MCP_SOCKET"
	GuestTokenEnv  = "SOUS_GUEST_MCP_TOKEN"
	maxGuestCalls  = 8
	ipcTimeout     = 5 * time.Second
)

type guestIPCRequest struct {
	Token string              `json:"token"`
	Call  guestwork.GuestCall `json:"call"`
}

type guestIPCResult struct {
	Result  json.RawMessage `json:"result,omitempty"`
	Nonce   string          `json:"nonce,omitempty"`
	Receipt string          `json:"receipt,omitempty"`
}

type guestIPCAck struct {
	Nonce string `json:"nonce"`
}

// GuestIPC lives in one per-agent private HOME. B must isolate the UID and
// writable HOME: a same-UID peer is not an independent security principal.
type GuestIPC struct {
	Path, Token string
	close       func()
}

func (s *GuestIPC) Close() { s.close() }

func nonce() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func sameToken(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// ListenGuestIPC starts a per-incarnation socket and token. Scope is derived by
// the bound caller, not from a UID, agent ID or authority supplied in a call.
func ListenGuestIPC(ctx context.Context, home string, invoke GuestCaller) (*GuestIPC, error) {
	dir, err := os.MkdirTemp(home, ".mcp-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	var once sync.Once
	ctx, stop := context.WithCancel(ctx)
	s := &GuestIPC{Path: path, Token: nonce(), close: func() {
		once.Do(func() { stop(); _ = ln.Close(); _ = os.Remove(dir) })
	}}
	if err := os.Chmod(path, 0o600); err != nil {
		s.Close()
		return nil, err
	}
	go func() {
		defer s.Close()
		defer context.AfterFunc(ctx, func() { _ = ln.Close() })()
		slots := make(chan struct{}, maxGuestCalls)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
				go func() { defer func() { <-slots }(); s.serve(ctx, conn, invoke) }()
			default:
				_ = conn.Close()
			}
		}
	}()
	return s, nil
}

func (s *GuestIPC) serve(ctx context.Context, conn net.Conn, invoke GuestCaller) {
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	_ = conn.SetReadDeadline(time.Now().Add(ipcTimeout))
	in := bufio.NewReaderSize(conn, guestwork.MaxGuestToolArgs+4096)
	var req guestIPCRequest
	if readGuestIPC(in, &req) != nil || !sameToken(req.Token, s.Token) || req.Call.Validate() != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(guestwork.MaxGuestAskWait + 2*ipcTimeout))
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	acks := make(chan string, 1)
	go func() {
		var ack guestIPCAck
		if readGuestIPC(in, &ack) != nil {
			cancel()
		}
		acks <- ack.Nonce
	}()
	result, err := invoke(callCtx, req.Call)
	if callCtx.Err() != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(ipcTimeout))
	if err != nil || len(result.Body) > guestwork.MaxGuestToolResult || !json.Valid(result.Body) || len(result.Receipt) > 128 {
		_ = guestwork.Encode(conn, guestIPCResult{})
		return
	}
	challenge := nonce()
	if guestwork.Encode(conn, guestIPCResult{Result: result.Body, Nonce: challenge, Receipt: result.Receipt}) != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(ipcTimeout))
	select {
	case token := <-acks:
		if result.Written != nil && ctx.Err() == nil && sameToken(token, challenge) {
			result.Written()
		}
	case <-ctx.Done():
	}
}

func readGuestIPC(r *bufio.Reader, out any) error {
	b, err := r.ReadSlice('\n')
	if err != nil {
		return err
	}
	return guestwork.StrictObject(b, out)
}

// GuestIPCClient generates one short-lived socket connection per MCP tool
// call. Dropping the socket cancels the driver's local wait.
func GuestIPCClient(path, token string) GuestCaller {
	return func(ctx context.Context, call guestwork.GuestCall) (GuestToolResult, error) {
		d := net.Dialer{Timeout: ipcTimeout}
		conn, err := d.DialContext(ctx, "unix", path)
		if err != nil {
			return GuestToolResult{}, err
		}
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		closeConn := func() { stop(); _ = conn.Close() }
		_ = conn.SetWriteDeadline(time.Now().Add(ipcTimeout))
		if err := guestwork.Encode(conn, guestIPCRequest{Token: token, Call: call}); err != nil {
			closeConn()
			return GuestToolResult{}, err
		}
		var reply guestIPCResult
		_ = conn.SetReadDeadline(time.Now().Add(guestwork.MaxGuestAskWait + ipcTimeout))
		if err := readGuestIPC(bufio.NewReaderSize(conn, guestwork.MaxGuestToolResult+4096), &reply); err != nil {
			closeConn()
			return GuestToolResult{}, err
		}
		if len(reply.Result) == 0 || len(reply.Result) > guestwork.MaxGuestToolResult || len(reply.Nonce) != 64 || len(reply.Receipt) > 128 {
			closeConn()
			return GuestToolResult{}, errGuestTool
		}
		return GuestToolResult{Body: reply.Result, Receipt: reply.Receipt, Written: func() {
			defer closeConn()
			_ = conn.SetWriteDeadline(time.Now().Add(ipcTimeout))
			_ = guestwork.Encode(conn, guestIPCAck{Nonce: reply.Nonce})
		}}, nil
	}
}
