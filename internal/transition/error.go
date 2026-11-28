// Copyright 2021-2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package transition

import (
	"strings"
	"unicode/utf8"

	"github.com/altessa-s/go-horai"
)

// NormalizeLastError replaces NUL and each invalid UTF-8 byte with U+FFFD
// and keeps at most [horai.MaxLastErrorLength] runes.
func NormalizeLastError(value string) string {
	var normalized strings.Builder

	count := 0
	for _, r := range value {
		if count == horai.MaxLastErrorLength {
			break
		}

		if r == 0 {
			r = utf8.RuneError
		}

		count++

		normalized.WriteRune(r)
	}

	return normalized.String()
}
