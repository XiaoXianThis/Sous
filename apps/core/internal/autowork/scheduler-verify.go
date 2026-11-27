package autowork

import (
	"context"
	"errors"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// ErrAgentVerificationDrainUnproven means the host could not prove the
// verification runtime has stopped. The scheduler retains its machine slot;
// startup must fence any surviving verification before admitting new work.
var ErrAgentVerificationDrainUnproven = errors.New("agent verification drain unproven")

// WithAgentVerificationSlot runs one host verification using the same machine
// budget as P2 and P3 work, without reserving a bot, pool, or project. Call it
// after StartupReady and outside any writer. Returning normally or with an
// ordinary error requires the runner to be drained. If cleanup cannot prove
// drain, return ErrAgentVerificationDrainUnproven (possibly wrapped) to retain
// the machine slot for this service's lifetime.
func (s *Service) WithAgentVerificationSlot(ctx context.Context, run func() error) error {
	if run == nil {
		return errors.New("agent verification requires a runner")
	}
	if err := s.reserveVerificationSlot(ctx); err != nil {
		return err
	}
	release := true
	defer func() {
		if release {
			s.mu.Lock()
			s.verifications--
			s.signalMachineFreed()
			s.mu.Unlock()
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	release = false // If the callback never returns, drain was not established.
	err := run()
	release = !errors.Is(err, ErrAgentVerificationDrainUnproven)
	return err
}

func (s *Service) reserveVerificationSlot(ctx context.Context) error {
	slots := s.machineSlots()
	// Subscribe before sampling durable occupancy. Keep this separate from the
	// scheduler's wake channel so neither waiter can consume the other's signal.
	leaseReleased := make(chan struct{}, 1)
	defer s.log.Listen(func(ev event.Event) {
		if ev.Type == event.BotAgentLeaseReleased {
			select {
			case leaseReleased <- struct{}{}:
			default:
			}
		}
	})()
	for {
		s.mu.Lock()
		live, err := s.log.Store.ActiveResourceLeases(ctx)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			s.mu.Unlock()
			return err
		}
		if s.machineUsage(live) < slots {
			s.verifications++
			s.mu.Unlock()
			return nil
		}
		localFreed := s.machineFreed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-localFreed:
		case <-leaseReleased:
		}
	}
}

// BotSlotCapacity samples the slot budgets used by admission. It does not
// predict an individual task's eligibility (pool, copy and authorization).
func (s *Service) BotSlotCapacity(ctx context.Context, botID, projectID string, botLimit int) (configured, free, limit, headroom int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	live, err := s.log.Store.ActiveResourceLeases(ctx)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	configured = s.machineSlots()
	free = max(0, configured-s.machineUsage(live))
	limit = max(0, min(botLimit, configured))
	projectKey := projectKeyOf(projectID)
	_, projectBusy := s.occupied[projectKey]
	botUsed := 0
	for _, local := range s.occupied {
		if local.botID == botID {
			botUsed++
		}
	}
	for _, lease := range live {
		if lease.Kind != store.WorkExecution {
			continue
		}
		if lease.BotID == botID {
			botUsed++
		}
		projectBusy = projectBusy || projectKeyOf(lease.ProjectID) == projectKey
	}
	if s.agents == nil || !s.log.Store.BotAgentsEnabled() {
		// P2 admits one worker per project, even when other slots are free.
		limit = min(1, limit)
		if projectBusy {
			return configured, free, limit, 0, nil
		}
	}
	return configured, free, limit, max(0, min(free, limit-botUsed)), nil
}

func (s *Service) machineSlots() int {
	if s.Slots > 0 {
		return s.Slots
	}
	return workstationDefaultSlots()
}

// machineUsage counts local work and durable execution leases, including
// draining leases. The caller holds s.mu and reads only unreleased leases.
func (s *Service) machineUsage(live []store.ResourceLease) int {
	used := len(s.occupied) + s.verifications
	for _, l := range live {
		if l.Kind == store.WorkExecution {
			used++
		}
	}
	return used
}

// signalMachineFreed wakes all local slot waiters and the task scheduler.
// The caller holds s.mu.
func (s *Service) signalMachineFreed() {
	close(s.machineFreed)
	s.machineFreed = make(chan struct{})
	s.poke()
}
