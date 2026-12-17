// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

// Package output writes the --json contract shared by every command.
package output

import (
	"encoding/json"
	"io"
)

// APIVersion changes only when --json output changes in a way that breaks readers.
const APIVersion = 1

// JSON writes v as indented JSON followed by a newline.
func JSON(w io.Writer, v any) error { return write(w, v, "  ") }

// CompactJSON writes v on one line, for answers too long to read by eye.
func CompactJSON(w io.Writer, v any) error { return write(w, v, "") }

func write(w io.Writer, v any, indent string) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", indent)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
