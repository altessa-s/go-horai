// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package control

import (
	"log/slog"

	horai "github.com/altessa-s/go-horai"
)

//go:generate optgen generate --type=options
//go:generate sh -c "sed -n '1,4p' options.go > .header.tmp && cat options_gen.go >> .header.tmp && mv .header.tmp options_gen.go"

type options struct {
	clock  horai.Clock
	logger *slog.Logger
}
