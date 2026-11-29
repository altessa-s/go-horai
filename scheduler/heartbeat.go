// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/altessa-s/go-atlas-core/types/nilcheck"

	horai "github.com/altessa-s/go-horai"
)

// startInstanceHeartbeat publishes the first record before startup reads task
// state. The returned function joins the writer before deleting its record.
func (s *Scheduler) startInstanceHeartbeat(startCtx, dispatchCtx context.Context, refresh <-chan struct{}) (func(), error) {
	started := s.opts.clock.Now()
	first := s.instanceState(started.Unix(), started)

	claimCtx, claimCancel := s.storageCtx(startCtx)
	claimed, err := s.control.ClaimInstance(claimCtx, first, started.Unix())

	claimCancel()

	if err != nil {
		return nil, err
	}

	if !claimed {
		return nil, horai.ErrInstanceIDInUse
	}

	ctx, cancel := context.WithCancel(context.WithoutCancel(dispatchCtx))

	done := make(chan struct{})
	go func() {
		defer close(done)

		s.heartbeat(ctx, started.Unix(), refresh)
	}()

	return func() {
		cancel()
		<-done

		deleteCtx, deleteCancel := s.storageCtx(context.WithoutCancel(dispatchCtx))
		defer deleteCancel()

		if err := s.control.DeleteInstance(deleteCtx, s.opts.instanceID); err != nil {
			s.metrics.StorageError("delete_instance")
			s.logger.ErrorContext(deleteCtx, "failed to delete scheduler instance", slog.Any("error", err))
		}
	}, nil
}

func (s *Scheduler) heartbeat(ctx context.Context, startedAt int64, refresh <-chan struct{}) {
	ticker := time.NewTicker(s.opts.heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-refresh:
		}

		state := s.instanceState(startedAt, s.opts.clock.Now())
		opCtx, cancel := s.storageCtx(ctx)
		err := s.control.PutInstance(opCtx, state)

		cancel()

		if err != nil && ctx.Err() == nil {
			s.metrics.StorageError("heartbeat")
			s.logger.ErrorContext(ctx, "failed to publish scheduler heartbeat", slog.Any("error", err))
		}
	}
}

func (s *Scheduler) instanceState(startedAt int64, now time.Time) *horai.InstanceState {
	s.mu.RLock()
	registered := len(s.tasks)
	s.mu.RUnlock()

	_, available, high := s.slots.snapshot()
	interval := s.opts.heartbeatInterval

	return &horai.InstanceState{
		ID:                         s.opts.instanceID,
		StartedAt:                  startedAt,
		HeartbeatAt:                now.Unix(),
		ExpiresAt:                  now.Add(interval).Add(interval).Add(interval).Unix(),
		Running:                    s.isRunning.Load(),
		Leader:                     nilcheck.IsNil(s.leaderElector) || s.leader.Load(),
		Ready:                      s.readiness == nil || s.ready.Load(),
		ExecutingTasks:             s.invocations.Load(),
		AvailableSlots:             int32(available),
		AvailableHighPrioritySlots: int32(high),
		RegisteredTasks:            int32(registered),
	}
}
