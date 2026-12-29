// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package query owns structured query parsing and capability planning. Only
// registered exact positive conjunctions are executable initially; unsupported
// syntax never becomes a post-filtered catalogue scan.
package query

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

type Registry string

const AdmissionReports Registry = "AdmissionReport/v1"

const (
	AdmissionReportKind = "AdmissionReport"
	repositoryUIDTerm   = "spec.repositoryRef.uid"
	commitTerm          = "spec.target.commit"
	previousCommitTerm  = "spec.target.previousCommit"
	refTerm             = "spec.target.ref"
)

// SupportedTerms returns the vocabulary implemented by the query compiler.
// Terms are usable only in the combinations accepted by Compile.
func SupportedTerms(registry Registry) []string {
	if registry != AdmissionReports {
		return nil
	}
	return []string{repositoryUIDTerm, commitTerm, previousCommitTerm, refTerm}
}

type Plan struct{ RepositoryUID, RevisionField, Revision, Ref string }
type Error struct{ Reason string }

func (e *Error) Error() string    { return "structured query: " + e.Reason }
func invalid(reason string) error { return &Error{Reason: reason} }

// Compile implements the first exact-index capability of the shared query
// owner. Boolean/ranked and other resource capabilities are not advertised.
func Compile(source string, registry Registry, decodeRepositoryID func(string) (string, error)) (Plan, error) {
	var plan Plan
	if len(source) > 8192 || !utf8.ValidString(source) {
		return plan, invalid("QUERY_LIMIT_EXCEEDED")
	}
	if registry != AdmissionReports {
		return plan, invalid("QUERY_TERM_UNSUPPORTED")
	}
	source = strings.TrimSpace(source)
	if source == "" {
		return plan, nil
	}
	seen := map[string]bool{}
	for terms := 0; source != ""; terms++ {
		if terms >= 3 {
			return Plan{}, invalid("QUERY_COMBINATION_UNSUPPORTED")
		}
		colon := strings.IndexByte(source, ':')
		if colon <= 0 {
			return Plan{}, invalid("QUERY_SYNTAX_INVALID")
		}
		field := source[:colon]
		if strings.ContainsFunc(field, unicode.IsSpace) {
			return Plan{}, invalid("QUERY_COMBINATION_UNSUPPORTED")
		}
		source = source[colon+1:]
		if !strings.HasPrefix(source, `"`) {
			return Plan{}, invalid("QUERY_SYNTAX_INVALID")
		}
		end := 1
		for ; end < len(source); end++ {
			if source[end] == '\\' {
				end++
				continue
			}
			if source[end] == '"' {
				break
			}
		}
		if end >= len(source) {
			return Plan{}, invalid("QUERY_SYNTAX_INVALID")
		}
		var value string
		if json.Unmarshal([]byte(source[:end+1]), &value) != nil || value == "" {
			return Plan{}, invalid("QUERY_SYNTAX_INVALID")
		}
		if seen[field] {
			return Plan{}, invalid("QUERY_COMBINATION_UNSUPPORTED")
		}
		seen[field] = true
		switch field {
		case repositoryUIDTerm:
			if decodeRepositoryID == nil {
				return Plan{}, invalid("QUERY_SYNTAX_INVALID")
			}
			uid, err := decodeRepositoryID(value)
			if err != nil {
				return Plan{}, invalid("QUERY_SYNTAX_INVALID")
			}
			id, err := uuid.Parse(uid)
			if err != nil || id == uuid.Nil || id.String() != uid {
				return Plan{}, invalid("QUERY_SYNTAX_INVALID")
			}
			plan.RepositoryUID = uid
		case commitTerm, previousCommitTerm:
			b, err := hex.DecodeString(value)
			if err != nil || (len(b) != 20 && len(b) != 32) || strings.ToLower(value) != value {
				return Plan{}, invalid("QUERY_SYNTAX_INVALID")
			}
			if plan.RevisionField != "" {
				return Plan{}, invalid("QUERY_COMBINATION_UNSUPPORTED")
			}
			plan.RevisionField, plan.Revision = field, value
		case refTerm:
			if len(value) > 1024 || !strings.HasPrefix(value, "refs/") || strings.ContainsAny(value, "\x00\r\n") {
				return Plan{}, invalid("QUERY_SYNTAX_INVALID")
			}
			plan.Ref = value
		default:
			return Plan{}, invalid("QUERY_TERM_UNSUPPORTED")
		}
		source = source[end+1:]
		if source != "" && !unicode.IsSpace(rune(source[0])) {
			return Plan{}, invalid("QUERY_SYNTAX_INVALID")
		}
		source = strings.TrimSpace(source)
		if strings.HasPrefix(source, "AND") && len(source) > 3 && unicode.IsSpace(rune(source[3])) {
			source = strings.TrimSpace(source[3:])
			if source == "" {
				return Plan{}, invalid("QUERY_SYNTAX_INVALID")
			}
		}
	}
	if plan.RepositoryUID == "" || plan.Revision == "" {
		return Plan{}, invalid("QUERY_COMBINATION_UNSUPPORTED")
	}
	return plan, nil
}

func (p Plan) Fingerprint() string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s", AdmissionReports, p.RepositoryUID, p.RevisionField, p.Revision, p.Ref)
}
