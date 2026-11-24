package plans

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Run asks the lead to triage when signals wait (a batch is full, the
// oldest waited BatchAge, or one is urgent) and closes finished plans,
// until ctx ends.
func (s *Service) Run(ctx context.Context) {
	every := s.Every
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.nudge:
		}
	}
}

// Tick runs one round of Run.
func (s *Service) Tick(ctx context.Context) {
	if err := s.checkTriage(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("plans: triage", "err", err)
	}
	s.complete(ctx)
}

// TriageThread returns the hidden thread the lead triages in, creating it.
func (s *Service) TriageThread(ctx context.Context) (string, error) {
	t, err := s.st().ThreadOfKind(ctx, event.KindTriage)
	if err == nil {
		return t.ID, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	ev := event.New(event.ThreadCreated, event.ActorSystem, "", event.ThreadCreatedPayload{Title: "分拣线索", Kind: event.KindTriage})
	ev.ThreadID = ev.ID
	if _, err := s.log.Append(ctx, ev); err != nil {
		return "", err
	}
	return ev.ThreadID, nil
}

// due reports whether pending signals call for a triage now.
func (s *Service) due(pending []store.Signal) (bool, int64, int) {
	if len(pending) == 0 {
		return false, 0, 0
	}
	var newest int64
	urgent := 0
	oldest := pending[0].CreatedAt
	for _, sg := range pending {
		newest = max(newest, sg.ReceivedSeq)
		oldest = min(oldest, sg.CreatedAt)
		if sg.Urgent {
			urgent++
		}
	}
	s.mu.Lock()
	fired, at := s.fired, s.at
	s.mu.Unlock()
	now := s.now()
	fresh := newest > fired // something came in since the last request
	var newUrgent bool
	for _, sg := range pending {
		newUrgent = newUrgent || (sg.Urgent && sg.ReceivedSeq > fired)
	}
	switch {
	case newUrgent:
		return true, newest, urgent
	case !fresh && now.Sub(at) < s.BatchAge:
		return false, 0, 0 // asked already; give the lead time
	case len(pending) >= s.BatchSize:
		return true, newest, urgent
	case now.UnixMilli()-oldest >= s.BatchAge.Milliseconds():
		return true, newest, urgent
	}
	return false, 0, 0
}

func (s *Service) checkTriage(ctx context.Context) error {
	pending, err := s.st().Signals(ctx, store.SignalFilter{AnyProject: true, Status: event.SignalPending, Limit: 1000})
	if err != nil {
		return err
	}
	ok, newest, urgent := s.due(pending)
	if !ok {
		return nil
	}
	thread, err := s.TriageThread(ctx)
	if err != nil {
		return err
	}
	content := fmt.Sprintf("收件箱里有 %d 条待分拣的线索", len(pending))
	if urgent > 0 {
		content += fmt.Sprintf("（其中 %d 条可能紧急）", urgent)
	}
	content += "。用 inbox_list 读取，再用 signal_triage 一次给出结果。"
	ev := event.New(event.TriggerFired, event.ActorSystem, thread, event.TriggerPayload{
		Kind: event.TriggerTriage, Key: fmt.Sprintf("triage:%d", newest), MessageID: ids.New(), Title: "分拣线索", Content: content, At: s.now().UnixMilli(),
	})
	if _, err := s.log.Append(ctx, ev); err != nil {
		return err
	}
	s.mu.Lock()
	s.fired, s.at = newest, s.now()
	s.mu.Unlock()
	return nil
}
