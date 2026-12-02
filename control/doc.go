// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

// Package control manages stored tasks and reads scheduler instance status from a process that runs no scheduler.
//
// A [Controller] works over a [horai.ControlStore]. It holds no task functions, starts no goroutines and has no
// lifecycle. Every operation is a read-modify-write loop over [horai.TaskStore.GetTask] and
// [horai.TaskStore.ReplaceTaskIf]: the caller's revision precondition, the state rule of the operation and the write
// that commits them are all evaluated against one version of the record.
//
// # Preconditions
//
// Each operation takes expected, the [horai.TaskState.ConfigRevision] the caller read. A positive value that differs
// from the stored one fails with [horai.ErrRevisionConflict]; zero applies the change without a revision check. The
// state rule of the operation applies in both cases.
//
// # Failure classes
//
//   - [horai.ErrTaskNotFound]: no such task.
//   - [horai.ErrRevisionConflict]: the precondition is false; retrying with the same expected cannot succeed.
//   - [horai.ErrInvalidTransition]: the state of the task refuses the operation. The error also matches the specific
//     sentinel that names the reason, and nothing was written.
//   - [schedule.ErrInvalid]: the SetSchedule argument does not parse or has no future activation. It does not match
//     [horai.ErrInvalidTransition].
//   - [ErrStoredScheduleInvalid]: the schedule stored on the task does not parse; a data fault, nothing is written.
//   - [horai.ErrConcurrentUpdate]: other writes kept winning for [MaxUpdateAttempts] rounds. Nothing was decided about
//     the precondition and a retry is safe.
//
// # Transition rules
//
// Checks apply in the order listed, after the revision check. Every operation refuses an unmanaged task first with
// [horai.ErrTaskUnmanaged].
//
//   - Pause: completed ([horai.ErrTaskCompleted]), disabled ([horai.ErrTaskDisabled]), paused ([horai.ErrTaskPaused]).
//     Allowed from active and running.
//   - Resume: completed, not paused ([horai.ErrTaskNotPaused]).
//   - Disable: completed. Allowed from active, running, paused and disabled; an accepted run request that is not yet
//     claimed is cleared.
//   - Enable: completed, not disabled ([horai.ErrTaskNotDisabled]).
//   - SkipNextRun: completed.
//   - SetSchedule: completed, one-shot ([horai.ErrTaskOneShot]).
//   - ResetSchedule: completed, one-shot.
//   - RequestRun: completed, disabled, an unfinished run ([horai.ErrRunInProgress]), then a waiting request ([horai.ErrRunPending]).
//
// Disabling a disabled task is accepted and counts as a configuration write; every other repeated transition is
// refused.
//
// # Snapshots
//
// Each method returns its own copy of the state it wrote, with Revision set to the fenced revision plus one. The
// record is not read again, because a later read could show another writer's change.
//
// # Instance status
//
// [Controller.Instances] returns every stored instance record ordered by ID and does not reduce it. The README
// documents the recommended reduction for a reader that must show one status.
package control
