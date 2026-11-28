// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package scheduler

import (
	"log/slog"

	"github.com/altessa-s/go-horai/internal/transition"

	horai "github.com/altessa-s/go-horai"
	schedtask "github.com/altessa-s/go-horai/task"
)

func (s *Scheduler) pendingRequests(tasks map[string]*registeredTask) []pendingTask {
	if s.control == nil {
		return nil
	}

	states, err := s.fetchRequestedRuns()
	if err != nil {
		s.metrics.StorageError("requested_runs")
		s.logger.ErrorContext(s.stopCtx, "failed to scan run requests", slog.Any("error", err))

		return nil
	}

	var pending []pendingTask

	for _, state := range states {
		if state.Status == horai.TaskStatusDisabled || state.Status == horai.TaskStatusCompleted {
			s.discardRequest(state)
			continue
		}

		task := tasks[state.ID]
		if task == nil || task.dispatched.Load() || !task.matches(state) {
			continue
		}

		pending = append(pending, pendingTask{task: task, state: state, trigger: schedtask.RunTriggerManual})
	}

	return pending
}

// Materialize the iterator before attempting any writes to the store.
func (s *Scheduler) fetchRequestedRuns() ([]*horai.TaskState, error) {
	ctx, cancel := s.storageCtx(s.stopCtx)
	defer cancel()

	var states []*horai.TaskState

	for state, err := range s.control.RequestedRuns(ctx) {
		if err != nil {
			return nil, err
		}

		if state.RunRequestID != "" && state.RunStartedAt == 0 {
			states = append(states, state)
		}
	}

	return states, nil
}

func (s *Scheduler) discardRequest(state *horai.TaskState) {
	ctx, cancel := s.storageCtx(s.stopCtx)
	defer cancel()

	fence := horai.FenceOf(state)
	transition.ClearRequest(state)
	state.UpdatedAt = s.opts.clock.Now().Unix()

	if _, err := s.storage.ReplaceTaskIf(ctx, state, fence); err != nil {
		s.metrics.StorageError("discard_request")
		s.logger.ErrorContext(ctx, "failed to discard run request", slog.String("task_id", state.ID), slog.Any("error", err))
	}
}
