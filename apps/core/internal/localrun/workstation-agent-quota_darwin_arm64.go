//go:build cgo && darwin && arm64

package localrun

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"regexp"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

type agentQuotaKernel interface {
	freeze(context.Context, uint32) (string, error)
	thaw(context.Context, string) error
}

type agentQuotaState struct {
	mu              sync.Mutex
	kernel          agentQuotaKernel
	binding         AgentQuotaBinding
	pid             uint32
	prompt, control uint64
	ready, failed   bool
	cause           error
	seq             int64
	pause           *AgentQuotaReceipt
	keepers         string
	execArgs        []string
}

var (
	quotaKey          = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$`)
	quotaNoncePattern = regexp.MustCompile(`^[A-Z2-7]{26}$`)
)

// EnableAgentQuota adds the optional host-only pause gate before Drive. It
// does not change the Guest stream or let the Guest issue control requests.
func (x *AgentWorkspace) EnableAgentQuota(ctx context.Context, b AgentQuotaBinding) error {
	if x.started || x.closed || x.drained || x.quota != nil || !quotaKey.MatchString(b.TaskID) || !quotaKey.MatchString(b.LeaseID) ||
		b.AgentID != x.Copy.spec.Agent || b.RuntimeEpoch <= 0 || b.SessionIncarnation <= 0 {
		return errors.New("quota_unproven: invalid quota binding")
	}
	r, err := readAgentFence(x.marker)
	if err != nil || !r.matches(x.Copy) || r.Phase != "active" {
		return errors.New("quota_unproven: original Guest boot not pinned")
	}
	boot, err := x.s.privateAgentBootID(ctx)
	if err != nil || boot != r.BootID {
		return errors.New("quota_unproven: original Guest boot not retained")
	}
	if r.QuotaNonce != "" {
		return errors.New("quota_unproven: prior quota admission is not fenced")
	}
	r.QuotaNonce = rand.Text()
	if err := writeAgentFence(x.marker, r); err != nil {
		return errors.Join(errors.New("quota_unproven: cannot seal quota admission"), err)
	}
	if err := x.s.stopProjectProcesses(ctx, x.user); err != nil {
		return err
	}
	k := guestQuotaKernel{s: x.s, user: x.user, cwd: x.cwd, mode: x.Copy.spec.Mode, boot: boot, nonce: r.QuotaNonce}
	if _, err := k.run(ctx, "prepare", ""); err != nil {
		return err
	}
	x.quota = &agentQuotaState{kernel: k, binding: b, execArgs: k.args("spawn", "")}
	return nil
}

// ServeAgentQuota serves one inherited private connection. A pause receipt
// exists only in this live runner. Restart or connection loss is not a resume.
func (x *AgentWorkspace) ServeAgentQuota(ctx context.Context, conn net.Conn) error {
	defer conn.Close()
	if x.quota == nil {
		return errors.New("quota_unproven: quota control is unavailable")
	}
	closeOnDone := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer closeOnDone()
	scan := bufio.NewScanner(conn)
	scan.Buffer(make([]byte, 1024), 4096)
	for scan.Scan() {
		var req AgentQuotaRequest
		reply := AgentQuotaReply{Version: AgentQuotaProtocol, Code: "quota_invalid_request"}
		if guestwork.StrictObject(scan.Bytes(), &req) == nil {
			reply = x.quota.request(ctx, req)
		}
		if err := conn.SetWriteDeadline(time.Now().Add(agentFrameWriteTimeout)); err != nil {
			return err
		}
		if err := json.NewEncoder(conn).Encode(reply); err != nil {
			return err
		}
		if reply.Code == "quota_unproven" || reply.Code == "quota_unsupported_version" {
			x.quota.mu.Lock()
			cause := x.quota.cause
			x.quota.mu.Unlock()
			return errors.Join(errors.New(reply.Code), cause)
		}
	}
	return scan.Err()
}

func (q *agentQuotaState) request(ctx context.Context, r AgentQuotaRequest) (out AgentQuotaReply) {
	out.Version = AgentQuotaProtocol
	if r.Version != AgentQuotaProtocol {
		out.Code = "quota_unsupported_version"
		return out
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed {
		out.Code = "quota_unproven"
		return out
	}
	switch r.Action {
	case "quiesce":
		if r.Binding == nil || *r.Binding != q.binding || r.Receipt != nil || r.NextLeaseID != "" {
			out.Code = "quota_binding_mismatch"
			return out
		}
		if !q.ready || q.pid == 0 || q.prompt != 0 || q.control != 0 || q.pause != nil {
			out.Code = "quota_not_idle"
			return out
		}
		id := rand.Text()
		if q.seq == 1<<63-1 {
			q.failed, q.cause, out.Code = true, errors.New("quota sequence exhausted"), "quota_unproven"
			return out
		}
		keep, err := q.kernel.freeze(ctx, q.pid)
		if err != nil || keep == "" {
			q.failed, q.cause, out.Code = true, err, "quota_unproven"
			return out
		}
		q.seq++
		q.keepers = keep
		receipt := AgentQuotaReceipt{AgentQuotaBinding: q.binding, ID: id, Seq: q.seq}
		q.pause = &receipt
		returned := receipt
		out.Receipt = &returned
	case "continue":
		if q.pause == nil || r.Receipt == nil || *r.Receipt != *q.pause || r.Binding != nil ||
			!quotaKey.MatchString(r.NextLeaseID) || r.NextLeaseID == q.binding.LeaseID {
			out.Code = "quota_stale_receipt"
			return out
		}
		if err := q.kernel.thaw(ctx, q.keepers); err != nil {
			q.failed, q.cause, out.Code = true, err, "quota_unproven"
			return out
		}
		q.binding.LeaseID = r.NextLeaseID
		q.pause, q.keepers = nil, ""
	default:
		out.Code = "quota_invalid_request"
	}
	return out
}

func (q *agentQuotaState) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.failed = true
}

func (q *agentQuotaState) ingest(line []byte, write func() error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed || q.pause != nil {
		return errors.New("quota_paused: Guest input refused")
	}
	var f guestwork.SessionFrame
	if err := guestwork.StrictObject(line, &f); err != nil || f.Version != guestwork.SessionVersion {
		return errors.New("invalid Guest input frame")
	}
	switch f.Type {
	case guestwork.Prompt:
		if !q.ready || q.prompt != 0 || q.control != 0 || f.ID == 0 {
			return errors.New("unexpected prompt on quota-controlled session")
		}
		q.prompt = f.ID
	case guestwork.Control:
		if q.control != 0 || f.ID == 0 {
			return errors.New("unexpected control on quota-controlled session")
		}
		q.control = f.ID
	}
	return write()
}

func (q *agentQuotaState) emit(line []byte, write func() error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed || q.pause != nil {
		return errors.New("quota_unproven: Guest output after fence")
	}
	var f guestwork.SessionFrame
	if err := guestwork.StrictObject(line, &f); err != nil || f.Version != guestwork.SessionVersion {
		return errors.New("invalid Guest output frame")
	}
	if err := write(); err != nil {
		return err
	}
	switch f.Type {
	case guestwork.SessionReady:
		var r guestwork.ReadySession
		q.ready = f.Decode(&r) == nil && r.Code == "" && guestwork.ValidACPSessionID(r.SessionID)
	case guestwork.TurnEnd:
		var r guestwork.TurnOutput
		if f.ID == q.prompt && f.ID > 0 && f.Decode(&r) == nil && r.Evidence == "acp_response" &&
			(r.Outcome == guestwork.TurnNormalEnd || r.Outcome == guestwork.TurnCancelDrained) {
			q.prompt = 0
		}
	case guestwork.ControlResult:
		if f.ID == q.control {
			q.control = 0
		}
	case guestwork.ProcessExit:
		q.failed = true
	}
	return nil
}

func quotaWrite(w io.Writer, data []byte) error {
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}
