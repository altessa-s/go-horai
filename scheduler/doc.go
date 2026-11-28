// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

// Package scheduler orchestrates durable task execution over horai ports.
// A store implementing the horai.ControlStore interface enables instance heartbeats
// and makes [Scheduler.Trigger] store a manual run request for a scheduler tick.
package scheduler
