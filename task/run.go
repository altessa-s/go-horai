// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package task

import "context"

// RunTrigger records how a task execution was initiated.
type RunTrigger int32

const (
	// RunTriggerUnspecified is the default for records without a stored trigger.
	RunTriggerUnspecified RunTrigger = 0
	// RunTriggerSchedule identifies an execution dispatched by the schedule.
	RunTriggerSchedule RunTrigger = 1
	// RunTriggerManual identifies an execution dispatched by a manual trigger or stored request.
	RunTriggerManual RunTrigger = 2
)

// String returns the lowercase trigger label, or "unspecified" for an unrecognized value.
func (t RunTrigger) String() string {
	switch t {
	case RunTriggerSchedule:
		return "schedule"
	case RunTriggerManual:
		return "manual"
	default:
		return "unspecified"
	}
}

// Run describes the execution a task function is invoked for.
type Run struct {
	ID        string
	Trigger   RunTrigger
	RequestID string // Stored request ID, stable across retries of the request.
}

type runContextKey struct{}

// ContextWithRun returns a child context carrying run.
func ContextWithRun(ctx context.Context, run Run) context.Context {
	return context.WithValue(ctx, runContextKey{}, run)
}

// RunFromContext returns the task execution carried by ctx, if any.
func RunFromContext(ctx context.Context) (Run, bool) {
	run, ok := ctx.Value(runContextKey{}).(Run)
	return run, ok
}
