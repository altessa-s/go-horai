// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package horaitest

import (
	"context"

	"github.com/altessa-s/go-horai"
	"github.com/altessa-s/go-horai/storage/storagetest"
)

// FaultControlStore forwards the full store and control contracts while allowing
// tests to intercept writes. Set hooks before concurrent use. A before-hook
// error prevents the write. After-hooks observe the forwarded call's outcome.
type FaultControlStore struct {
	storagetest.ControlTestStore

	BeforeClaimRun          func(ctx context.Context, id string, claim horai.RunClaim) error
	AfterClaimRun           func(ctx context.Context, id string, claim horai.RunClaim, won bool, err error)
	BeforeClaimRequestedRun func(ctx context.Context, id string, claim horai.RequestedRunClaim) error
	AfterClaimRequestedRun  func(ctx context.Context, id string, claim horai.RequestedRunClaim, won bool, err error)
	BeforeAddHistory        func(ctx context.Context, entry *horai.TaskHistory) error
	AfterAddHistory         func(ctx context.Context, entry *horai.TaskHistory, err error)
	BeforePutInstance       func(ctx context.Context, state *horai.InstanceState) error
	AfterPutInstance        func(ctx context.Context, state *horai.InstanceState, err error)
	BeforeReplaceTaskIf     func(ctx context.Context, state *horai.TaskState, fence horai.TaskFence) error
	AfterReplaceTaskIf      func(ctx context.Context, state *horai.TaskState, fence horai.TaskFence, replaced bool, err error)
}

var _ storagetest.ControlTestStore = (*FaultControlStore)(nil)

// ClaimRun forwards the operation with the configured hooks.
func (s *FaultControlStore) ClaimRun(ctx context.Context, id string, claim horai.RunClaim) (bool, error) {
	if s.BeforeClaimRun != nil {
		if err := s.BeforeClaimRun(ctx, id, claim); err != nil {
			return false, err
		}
	}

	won, err := s.ControlTestStore.ClaimRun(ctx, id, claim)
	if s.AfterClaimRun != nil {
		s.AfterClaimRun(ctx, id, claim, won, err)
	}

	return won, err
}

// ClaimRequestedRun forwards the operation with the configured hooks.
func (s *FaultControlStore) ClaimRequestedRun(ctx context.Context, id string, claim horai.RequestedRunClaim) (bool, error) {
	if s.BeforeClaimRequestedRun != nil {
		if err := s.BeforeClaimRequestedRun(ctx, id, claim); err != nil {
			return false, err
		}
	}

	won, err := s.ControlTestStore.ClaimRequestedRun(ctx, id, claim)
	if s.AfterClaimRequestedRun != nil {
		s.AfterClaimRequestedRun(ctx, id, claim, won, err)
	}

	return won, err
}

// AddHistory forwards the operation with the configured hooks.
func (s *FaultControlStore) AddHistory(ctx context.Context, entry *horai.TaskHistory) error {
	if s.BeforeAddHistory != nil {
		if err := s.BeforeAddHistory(ctx, entry); err != nil {
			return err
		}
	}

	err := s.ControlTestStore.AddHistory(ctx, entry)
	if s.AfterAddHistory != nil {
		s.AfterAddHistory(ctx, entry, err)
	}

	return err
}

// PutInstance forwards the operation with the configured hooks.
func (s *FaultControlStore) PutInstance(ctx context.Context, state *horai.InstanceState) error {
	if s.BeforePutInstance != nil {
		if err := s.BeforePutInstance(ctx, state); err != nil {
			return err
		}
	}

	err := s.ControlTestStore.PutInstance(ctx, state)
	if s.AfterPutInstance != nil {
		s.AfterPutInstance(ctx, state, err)
	}

	return err
}

// ReplaceTaskIf forwards the operation with the configured hooks.
func (s *FaultControlStore) ReplaceTaskIf(ctx context.Context, state *horai.TaskState, fence horai.TaskFence) (bool, error) {
	if s.BeforeReplaceTaskIf != nil {
		if err := s.BeforeReplaceTaskIf(ctx, state, fence); err != nil {
			return false, err
		}
	}

	replaced, err := s.ControlTestStore.ReplaceTaskIf(ctx, state, fence)
	if s.AfterReplaceTaskIf != nil {
		s.AfterReplaceTaskIf(ctx, state, fence, replaced, err)
	}

	return replaced, err
}
