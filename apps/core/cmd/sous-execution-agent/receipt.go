package main

import (
	"crypto/rand"
	"encoding/json"
	"sync"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/sousmcp"
)

const maxToolReceipts = 64

type pendingToolReceipt struct {
	proof             guestwork.MCPReceipt
	written, observed bool
}

// Every marker belongs to exactly one turn and result. A local write and the
// ACP notification can arrive in either order. Neither is sufficient alone.
type toolReceipts struct {
	mu      sync.Mutex
	pending map[string]pendingToolReceipt
}

func (t *toolReceipts) add(proof guestwork.MCPReceipt) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.pending) >= maxToolReceipts {
		return ""
	}
	if t.pending == nil {
		t.pending = make(map[string]pendingToolReceipt)
	}
	marker := rand.Text()
	t.pending[marker] = pendingToolReceipt{proof: proof}
	return marker
}

func (t *toolReceipts) see(marker string, written bool) (guestwork.MCPReceipt, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.pending[marker]
	if !ok {
		return guestwork.MCPReceipt{}, false
	}
	if written {
		v.written = true
	} else {
		v.observed = true
	}
	if !v.written || !v.observed {
		t.pending[marker] = v
		return guestwork.MCPReceipt{}, false
	}
	delete(t.pending, marker)
	return v.proof, true
}

func (d *sessionDriver) signalToolReceipt(turn *activePrompt, marker string, written bool) {
	if proof, ok := turn.receipts.see(marker, written); ok {
		// Must not block the ACP reader. An overflow leaves delivery unconfirmed.
		select {
		case d.receipts <- proof:
		default:
		}
	}
}

type toolReceiptPath uint8

const (
	rawOutputMeta toolReceiptPath = iota
	codexResultMeta
)

// The path registry is independent of the qualified capability matrix. An
// adapter upgrade must not inherit a version-specific evidence path.
func receiptPath(helper, version string) toolReceiptPath {
	if helper == "codex" && version == "2.10.0" {
		return codexResultMeta
	}
	return rawOutputMeta
}

// acpToolReceipt only accepts the marker at the adapter's registered path in
// a completed tool update. Never try alternate paths or inspect model text.
func acpToolReceipt(u acp.Update, path toolReceiptPath) string {
	if u.Kind != "tool_call_update" || u.Status != "completed" || u.ToolCallID == "" || len(u.Raw) > 4*guestwork.MaxGuestToolResult+4096 {
		return ""
	}
	var update, output, meta map[string]json.RawMessage
	if guestwork.StrictObject(u.Raw, &update) != nil || json.Unmarshal(update["rawOutput"], &output) != nil {
		return ""
	}
	container := output
	switch path {
	case rawOutputMeta:
	case codexResultMeta:
		container = nil
		if json.Unmarshal(output["result"], &container) != nil {
			return ""
		}
	default:
		return ""
	}
	if json.Unmarshal(container["_meta"], &meta) != nil {
		return ""
	}
	var kind, status, id, marker string
	if json.Unmarshal(update["sessionUpdate"], &kind) != nil || kind != u.Kind ||
		json.Unmarshal(update["status"], &status) != nil || status != u.Status ||
		json.Unmarshal(update["toolCallId"], &id) != nil || id != u.ToolCallID ||
		json.Unmarshal(meta[sousmcp.GuestReceiptMeta], &marker) != nil || len(marker) > 128 {
		return ""
	}
	return marker
}
