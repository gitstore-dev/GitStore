// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package diagnostic owns the dependency-free finding values shared by
// admission, response extensions and durable report storage.
package diagnostic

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
}
