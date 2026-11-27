package brain

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/trust"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tunnel"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tunnel/tunneltest"
)

func TestSnapshotKeyRotation(t *testing.T) {
	ctx := t.Context()
	w := tunneltest.NewWorld(t)
	primary := w.AddNode("primary", 0)
	standby := w.AddNode("standby", 1)
	old := tunneltest.DomainKey{Epoch: 1, Key: trust.RandomBytes(32)}
	rotated := tunneltest.DomainKey{Epoch: 2, Key: trust.RandomBytes(32)}
	w.PutDomainEpochs(old)

	c := w.Client(primary, tunnel.Config{})
	reader := w.Client(standby, tunnel.Config{})
	b := &Brain{Root: t.TempDir(), NodeID: primary.ID, C: c, term: 1}
	cfg, err := config.ForBrain(DataDir(b.Root), tunneltest.Origin, filepath.Join(b.Root, "brain.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	b.h, err = hub.Open(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.h.Close() })
	// Force repeated chunks in a single manifest and shared chunks across
	// successive publications even if the SQLite backup layout changes.
	fixture := make([]byte, 4*cdcMax)
	if err := os.WriteFile(filepath.Join(DataDir(b.Root), "stable.bin"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	thread, err := b.h.Log.EnsureMainThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	appendMessage := func(text string) {
		t.Helper()
		if _, err := b.h.Log.Append(ctx, event.New(event.MessageUser, event.ActorUser, thread,
			event.MessagePayload{MessageID: text, Content: text})); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(key tunneltest.DomainKey, after int64) int64 {
		t.Helper()
		tunneltest.Eventually(t, "primary observes the current encryption key", func() bool {
			epoch, actual, err := b.domainKey(0)
			return err == nil && epoch == key.Epoch && bytes.Equal(actual, key.Key)
		})
		now := c.Now()
		lease, _, has := c.Lease()
		if has && !lease.Live(now) {
			b.term = lease.Term + 1
		}
		if (!has || time.Unix(lease.Exp, 0).Sub(now) < time.Second) && !b.claim(ctx, b.term) {
			t.Fatal("primary did not obtain the snapshot lease")
		}
		if err := b.snapshot(ctx, false); err != nil {
			t.Fatal(err)
		}
		var seq int64
		tunneltest.Eventually(t, "standby observes the new encrypted snapshot", func() bool {
			m, ok := reader.Snapshot()
			seq = m.Seq
			return ok && m.Holder == primary.ID && m.Epoch == key.Epoch && seq > after
		})
		return seq
	}
	restore := func(seq int64, want ...string) {
		t.Helper()
		// An empty destination forces download, decryption, integrity checks
		// and database installation rather than the local sequence fast path.
		dst := &Brain{Root: t.TempDir(), NodeID: standby.ID, C: reader}
		if err := dst.restore(ctx); err != nil || dst.snapSeq != seq {
			t.Fatalf("standby restore: seq=%d, want %d (%v)", dst.snapSeq, seq, err)
		}
		data, err := os.ReadFile(filepath.Join(DataDir(dst.Root), "stable.bin"))
		if err != nil || !bytes.Equal(data, fixture) {
			t.Fatalf("restored attachment changed: %v", err)
		}
		st, err := store.Open(filepath.Join(DataDir(dst.Root), "hub.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		messages, err := st.MessagesAfter(ctx, thread, 0)
		var got []string
		for _, m := range messages {
			got = append(got, m.Content)
		}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("restored messages = %q, want %q (%v)", got, want, err)
		}
	}

	const first, second = "before-rotation", "after-rotation"
	appendMessage(first)
	seq1 := publish(old, 0)
	restore(seq1, first)
	firstManifest, _ := reader.Snapshot()
	repeated := false
	digests := make(map[string]string)
	for i, name := range firstManifest.Names {
		sum := firstManifest.Chunks[i]
		if prior := digests[name]; prior != "" {
			repeated = true
			if prior != sum {
				t.Fatal("the same stored chunk has multiple digests")
			}
		}
		digests[name] = sum
	}
	appendMessage(second)
	seq1 = publish(old, seq1)
	restore(seq1, first, second)
	secondManifest, _ := reader.Snapshot()
	shared := false
	for i, name := range secondManifest.Names {
		if prior := digests[name]; prior != "" {
			shared = true
			if prior != secondManifest.Chunks[i] {
				t.Fatal("reused chunk digest changed between manifests")
			}
		}
	}
	if !repeated || !shared {
		t.Fatal("fixture did not exercise duplicate and reused chunks")
	}

	w.PutDomainEpochs(rotated, old)
	tunneltest.Eventually(t, "standby observes both keys while epoch 1 is still published", func() bool {
		d := reader.Domain()
		if d == nil || len(d.Epochs) != 2 {
			return false
		}
		key, err := d.Key(old.Epoch, standby.ID, standby.KEM)
		m, ok := reader.Snapshot()
		return err == nil && bytes.Equal(key, old.Key) && ok && m.Seq == seq1 && m.Epoch == old.Epoch
	})
	restore(seq1, first, second)
	// Key rotation publishes a new snapshot even without a new event.
	seq2 := publish(rotated, seq1)
	restore(seq2, first, second)

	// Only retire epoch 1 after actually recovering the epoch 2 snapshot.
	w.RewrapDomain(rotated.Key, rotated.Epoch)
	tunneltest.Eventually(t, "standby has only the rotated key", func() bool {
		d := reader.Domain()
		if d == nil || len(d.Epochs) != 1 {
			return false
		}
		_, oldErr := d.Key(old.Epoch, standby.ID, standby.KEM)
		key, newErr := d.Key(rotated.Epoch, standby.ID, standby.KEM)
		return oldErr != nil && newErr == nil && bytes.Equal(key, rotated.Key)
	})
	restore(seq2, first, second)
}
