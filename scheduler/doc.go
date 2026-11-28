// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

// Package scheduler orchestrates durable task execution over horai ports.
// A store implementing the horai.ControlStore interface enables instance heartbeats
// and lets ticks claim stored requests created by the controller. [Scheduler.Trigger]
// dispatches a manual run locally with an empty request ID. A stored request
// accepted concurrently is separate and both runs can execute.
package scheduler
