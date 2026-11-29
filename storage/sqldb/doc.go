// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

// Package sqldb implements durable scheduler storage and the control storage
// port on PostgreSQL, MySQL and MariaDB through database/sql.
//
// The caller owns the database handle and driver. New validates configuration
// without I/O. Call Store.EnsureSchema before using the store to create or
// upgrade its tasks, history and instances tables.
package sqldb
