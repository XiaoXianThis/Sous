package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
)

const agentQuotaLineLimit = 4096

var errAgentQuotaUnproven = errors.New("agent quota control could not prove the requested transition")

// This socket belongs to one live runner, not to the Guest NDJSON session.
// A failed exchange poisons it: the owner must use terminal drain, not retry.
type agentQuotaControl struct {
	mu      sync.Mutex
	conn    net.Conn
	reader  *bufio.Reader
	binding localrun.AgentQuotaBinding
	paused  localrun.AgentQuotaReceipt
	lastSeq int64
}

func newAgentQuotaControl(conn net.Conn, binding localrun.AgentQuotaBinding) *agentQuotaControl {
	return &agentQuotaControl{conn: conn, reader: bufio.NewReaderSize(conn, agentQuotaLineLimit), binding: binding}
}

func (q *agentQuotaControl) close() { _ = q.conn.Close() }

func (q *agentQuotaControl) quiesce(ctx context.Context, binding localrun.AgentQuotaBinding) (localrun.AgentQuotaReceipt, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if binding != q.binding || q.paused.ID != "" {
		q.close()
		return localrun.AgentQuotaReceipt{}, errAgentQuotaUnproven
	}
	reply, err := q.exchange(ctx, localrun.AgentQuotaRequest{Action: "quiesce", Binding: &binding}, nil)
	if err != nil || reply.Receipt == nil || reply.Receipt.AgentQuotaBinding != binding || reply.Receipt.ID == "" || reply.Receipt.Seq <= q.lastSeq {
		q.close()
		return localrun.AgentQuotaReceipt{}, errors.Join(errAgentQuotaUnproven, err)
	}
	q.paused, q.lastSeq = *reply.Receipt, reply.Receipt.Seq
	return q.paused, nil
}

func (q *agentQuotaControl) resume(ctx context.Context, receipt localrun.AgentQuotaReceipt, nextLease string, admit func(func() error) error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if admit == nil || q.paused.ID == "" || q.paused != receipt || nextLease == "" || nextLease == q.binding.LeaseID {
		q.close()
		return errAgentQuotaUnproven
	}
	reply, err := q.exchange(ctx, localrun.AgentQuotaRequest{Action: "continue", Receipt: &receipt, NextLeaseID: nextLease}, admit)
	if err != nil || reply.Receipt != nil {
		q.close()
		return errors.Join(errAgentQuotaUnproven, err)
	}
	q.binding.LeaseID = nextLease
	q.paused = localrun.AgentQuotaReceipt{}
	return nil
}

func (q *agentQuotaControl) exchange(ctx context.Context, req localrun.AgentQuotaRequest, admit func(func() error) error) (reply localrun.AgentQuotaReply, err error) {
	if err := ctx.Err(); err != nil {
		return reply, err
	}
	end := time.Now().Add(35 * time.Second)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(end) {
		end = deadline
	}
	if err := q.conn.SetDeadline(end); err != nil {
		return reply, err
	}
	stop := context.AfterFunc(ctx, q.close)
	defer stop()
	req.Version = localrun.AgentQuotaProtocol
	line, err := json.Marshal(req)
	if err != nil || len(line)+1 > agentQuotaLineLimit {
		return reply, errAgentQuotaUnproven
	}
	line = append(line, '\n')
	send := func() error {
		writeEnd := time.Now().Add(time.Second)
		if end.Before(writeEnd) {
			writeEnd = end
		}
		if err := q.conn.SetWriteDeadline(writeEnd); err != nil {
			return err
		}
		n, err := q.conn.Write(line)
		if err == nil && n != len(line) {
			return io.ErrShortWrite
		}
		return err
	}
	if admit == nil {
		err = send()
	} else {
		err = admit(send) // Serialize the request, not the host's reply, with revocation.
	}
	if err != nil {
		return reply, err
	}
	line, err = q.reader.ReadSlice('\n')
	if err != nil {
		return reply, err
	}
	if guestwork.StrictObject(line, &reply) != nil || reply.Version != localrun.AgentQuotaProtocol || reply.Code != "" {
		return reply, errAgentQuotaUnproven
	}
	if !stop() || ctx.Err() != nil {
		return reply, errAgentQuotaUnproven
	}
	return reply, nil
}
