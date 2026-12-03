// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package diagnostic owns the dependency-free finding values shared by
// admission, response extensions and durable report storage.
package diagnostic

import (
	"io/fs"
	"strconv"
	"strings"
)

type DiagnosticLevel string

const (
	LevelFailure DiagnosticLevel = "FAILURE"
	LevelWarning DiagnosticLevel = "WARNING"
	LevelNotice  DiagnosticLevel = "NOTICE"
)

// Diagnostic is one machine-readable finding. Producers supply sanitized text;
// File and Field identify manifest-level problems without granting disclosure.
type Diagnostic struct {
	Reason  string
	Message string
	Level   DiagnosticLevel
	File    string
	Field   string
	// Omitting an absent region preserves existing persisted bytes and hashes.
	Region *Region `json:",omitempty"`
}

// Region uses 1-based lines and Unicode-code-point columns, with an exclusive
// end column. Zero optional coordinates mean unknown, not an inferred location.
type Region struct {
	StartLine   int32
	StartColumn int32 `json:",omitempty"`
	EndLine     int32 `json:",omitempty"`
	EndColumn   int32 `json:",omitempty"`
}

func (r *Region) Valid() bool {
	if r == nil || r.StartLine < 1 || r.StartColumn < 0 || r.EndLine < 0 || r.EndColumn < 0 {
		return false
	}
	endLine := r.EndLine
	if endLine == 0 {
		endLine = r.StartLine
	}
	return endLine >= r.StartLine && (endLine != r.StartLine || r.EndColumn == 0 || r.EndColumn >= r.StartColumn)
}

// ValidFile recognizes portable repository-relative paths, without accessing
// a filesystem or resolving source contents.
func ValidFile(file string) bool {
	return file != "" && fs.ValidPath(file) && file != "." && !strings.ContainsAny(file, "\\\x00\r\n") && !(len(file) >= 2 && file[1] == ':')
}

func (d Diagnostic) Clone() Diagnostic {
	if d.Region != nil {
		value := *d.Region
		d.Region = &value
	}
	return d
}

func CloneAll(in []Diagnostic) []Diagnostic {
	if in == nil {
		return nil
	}
	out := make([]Diagnostic, len(in))
	for i, d := range in {
		out[i] = d.Clone()
	}
	return out
}

// Normalized omits invalid/unlocated regions without changing the finding or
// inventing coordinates. Producers remain responsible for source/redaction truth.
func (d Diagnostic) Normalized() Diagnostic {
	d = d.Clone()
	if !ValidFile(d.File) || !d.Region.Valid() {
		d.Region = nil
	}
	return d
}

func (d Diagnostic) RegionFields() map[string]any {
	r := d.Normalized().Region
	if r == nil {
		return nil
	}
	out := map[string]any{"startLine": r.StartLine}
	if r.StartColumn != 0 {
		out["startColumn"] = r.StartColumn
	}
	if r.EndLine != 0 {
		out["endLine"] = r.EndLine
	}
	if r.EndColumn != 0 {
		out["endColumn"] = r.EndColumn
	}
	return out
}

func (d Diagnostic) Location() string {
	r := d.Normalized().Region
	if r == nil {
		return d.File
	}
	location := d.File + ":" + strconv.FormatInt(int64(r.StartLine), 10)
	if r.StartColumn != 0 {
		location += ":" + strconv.FormatInt(int64(r.StartColumn), 10)
	}
	return location
}
