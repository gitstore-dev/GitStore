// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package admission

import (
	"strings"

	catalogv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/catalog/v1"
	"github.com/gitstore-dev/gitstore/api/internal/admission/diagnostic"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// Phase identifies which side of the ref update an admission rejection
// happened on.
type Phase string

const (
	// PhasePreReceive rejections happen before any commit: nothing changed.
	PhasePreReceive Phase = "PRE_RECEIVE"
	// PhasePostReceive rejections happen after the ref moved: the commit
	// exists, the last accepted generation is kept.
	PhasePostReceive Phase = "POST_RECEIVE"
)

// DiagnosticLevel is the severity of one diagnostic entry.
type DiagnosticLevel = diagnostic.DiagnosticLevel

const (
	LevelFailure = diagnostic.LevelFailure
	LevelWarning = diagnostic.LevelWarning
	LevelNotice  = diagnostic.LevelNotice
)

// Diagnostic is one machine-readable finding. Reason is required; File and
// Field are set for manifest-level problems.
type Diagnostic = diagnostic.Diagnostic

type DiagnosticRegion = diagnostic.Region

// Code is the kind-neutral domain error code.
type Code string

const (
	CodeAdmissionRejected     Code = "ADMISSION_REJECTED"
	CodeAlreadyExists         Code = "ALREADY_EXISTS"
	CodeNotFound              Code = "NOT_FOUND"
	CodeConflict              Code = "CONFLICT"
	CodeFailedPrecondition    Code = "FAILED_PRECONDITION"
	CodeBadUserInput          Code = "BAD_USER_INPUT"
	CodeForbidden             Code = "FORBIDDEN"
	CodeUnsupportedCapability Code = "UNSUPPORTED_CAPABILITY"
)

// ReasonValidationFailed is the fallback reason for validation errors whose
// constraint has no specific mapping.
const ReasonValidationFailed = "VALIDATION_FAILED"

// Error is the kind-neutral domain error. Its GraphQL form carries at most
// four extension keys: code (always), diagnostics, phase (only for
// ADMISSION_REJECTED) and commit (only for POST_RECEIVE).
type Error struct {
	Code        Code
	Phase       Phase
	CommitSHA   string
	Diagnostics []Diagnostic
	// Message overrides the error text for codes other than
	// ADMISSION_REJECTED, whose text is always the formatted rejection.
	Message string
}

// NewError builds an error with a single FAILURE diagnostic.
func NewError(code Code, reason, message string) *Error {
	return &Error{Code: code, Diagnostics: []Diagnostic{{Reason: reason, Message: message, Level: LevelFailure}}}
}

// ResourceNotFound uses the same domain envelope at authorization and lookup boundaries.
func ResourceNotFound(kind, message string) *gqlerror.Error {
	switch strings.ToLower(kind) {
	case "productvariant":
		kind = "PRODUCT_VARIANT"
	case "categorytaxonomy":
		kind = "CATEGORY"
	}
	return NewError(CodeNotFound, strings.ToUpper(kind)+"_NOT_FOUND", message).ToGQLError()
}

// Rejected builds an ADMISSION_REJECTED error for the given phase.
func Rejected(phase Phase, commitSHA string, diagnostics []Diagnostic) *Error {
	return &Error{Code: CodeAdmissionRejected, Phase: phase, CommitSHA: commitSHA, Diagnostics: diagnostic.CloneAll(diagnostics)}
}

// Reason returns the first diagnostic's reason, or "" when there is none.
func (e *Error) Reason() string {
	if e == nil || len(e.Diagnostics) == 0 {
		return ""
	}
	return e.Diagnostics[0].Reason
}

// Error returns the rejection text. For ADMISSION_REJECTED it is byte-identical
// to the text a Git push carries for the same manifest.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Code == CodeForbidden {
		return "forbidden"
	}
	if e.Code == CodeAdmissionRejected {
		return FormatRejection(e.Diagnostics)
	}
	if e.Message != "" {
		return e.Message
	}
	messages := make([]string, 0, len(e.Diagnostics))
	for _, d := range e.Diagnostics {
		if d.Message != "" {
			messages = append(messages, d.Message)
		}
	}
	if len(messages) == 0 {
		return strings.ToLower(strings.ReplaceAll(string(e.Code), "_", " "))
	}
	return strings.Join(messages, "; ")
}

// ToGQLError renders the four-key envelope, omitting absent keys.
func (e *Error) ToGQLError() *gqlerror.Error {
	extensions := map[string]any{"code": string(e.Code)}
	if e.Code != CodeForbidden && len(e.Diagnostics) > 0 {
		diagnostics := make([]map[string]any, 0, len(e.Diagnostics))
		for _, d := range e.Diagnostics {
			entry := map[string]any{"reason": d.Reason, "message": d.Message, "level": string(levelOrFailure(d.Level))}
			if d.File != "" {
				entry["file"] = d.File
			}
			if d.Field != "" {
				entry["field"] = d.Field
			}
			if region := d.RegionFields(); region != nil {
				entry["region"] = region
			}
			diagnostics = append(diagnostics, entry)
		}
		extensions["diagnostics"] = diagnostics
	}
	if e.Code == CodeAdmissionRejected && e.Phase != "" {
		extensions["phase"] = string(e.Phase)
		if e.Phase == PhasePostReceive && e.CommitSHA != "" {
			extensions["commit"] = e.CommitSHA
		}
	}
	return &gqlerror.Error{Message: e.Error(), Extensions: extensions}
}

func levelOrFailure(level DiagnosticLevel) DiagnosticLevel {
	if level == "" {
		return LevelFailure
	}
	return level
}

// FormatRejection joins diagnostics as "file: message; …" ("message" when
// there is no file), matching the Git service's push rejection text.
func FormatRejection(diagnostics []Diagnostic) string {
	parts := make([]string, 0, len(diagnostics))
	for _, d := range diagnostics {
		if d.File == "" {
			parts = append(parts, d.Message)
		} else {
			parts = append(parts, d.Location()+": "+d.Message)
		}
	}
	return strings.Join(parts, "; ")
}

// FromValidationErrors converts catalog validation errors into FAILURE
// diagnostics, deriving Reason from the constraint.
func FromValidationErrors(errs []*catalogv1.ValidationError) []Diagnostic {
	if len(errs) == 0 {
		return nil
	}
	diagnostics := make([]Diagnostic, 0, len(errs))
	for _, e := range errs {
		d := Diagnostic{
			Reason:  ReasonForConstraint(e.GetField(), e.GetConstraint()),
			Message: e.GetMessage(),
			Level:   LevelFailure,
			File:    e.GetFilePath(),
			Field:   e.GetField(),
		}
		if r := e.GetRegion(); r != nil {
			d.Region = &DiagnosticRegion{StartLine: r.GetStartLine(), StartColumn: r.GetStartColumn(), EndLine: r.GetEndLine(), EndColumn: r.GetEndColumn()}
		}
		diagnostics = append(diagnostics, d.Normalized())
	}
	return diagnostics
}

// DiagnosticRegionToProto preserves validated producer coordinates without
// inventing a location when source evidence is absent or invalid.
func DiagnosticRegionToProto(d Diagnostic) *catalogv1.DiagnosticRegion {
	r := d.Normalized().Region
	if r == nil {
		return nil
	}
	return &catalogv1.DiagnosticRegion{StartLine: r.StartLine, StartColumn: r.StartColumn, EndLine: r.EndLine, EndColumn: r.EndColumn}
}

// ReasonForConstraint maps a validation constraint to a diagnostic reason.
// Unmapped constraints fall back to VALIDATION_FAILED.
func ReasonForConstraint(field, constraint string) string {
	switch constraint {
	case "DuplicateSKU":
		return "SKU_CONFLICT"
	case "translation/MalformedSource":
		return "TRANSLATION_MALFORMED_SOURCE"
	case "translation/UnknownField":
		return "TRANSLATION_UNKNOWN_FIELD"
	case "translation/Required":
		return "REQUIRED_FIELD"
	case "translation/InvalidMetadata":
		return "INVALID_FIELD"
	case "translation/InvalidEncoding":
		return "TRANSLATION_INVALID_ENCODING"
	case "translation/InvalidLocale":
		return "TRANSLATION_INVALID_LOCALE"
	case "translation/InvalidText":
		return "TRANSLATION_INVALID_TEXT"
	case "translation/InvalidPath":
		return "TRANSLATION_INVALID_PATH"
	case "translation/UnsupportedResource":
		return "INVALID_ENVELOPE"
	case "translation/UnsupportedTarget":
		return "TRANSLATION_UNSUPPORTED_TARGET"
	case "translation/UnsupportedField":
		return "TRANSLATION_UNSUPPORTED_FIELD"
	case "translation/CrossNamespaceRef":
		return "CROSS_NAMESPACE_REFERENCE"
	case "translation/EmptyTranslation":
		return "TRANSLATION_EMPTY_CONTENT"
	case "translation/OverlappingPaths":
		return "TRANSLATION_OVERLAPPING_PATHS"
	case "translation/ReferenceBoundary":
		return "TRANSLATION_REFERENCE_BOUNDARY"
	case "translation/FieldMissing":
		return "TRANSLATION_FIELD_MISSING"
	case "translation/AmbiguousSelector":
		return "TRANSLATION_AMBIGUOUS_SELECTOR"
	case "translation/PinMismatch":
		return "TRANSLATION_PIN_MISMATCH"
	case "translation/LimitExceeded":
		return "TRANSLATION_LIMIT_EXCEEDED"
	case "namespace-required":
		return ReasonNamespaceRequired
	case "namespace-forbidden":
		return ReasonNamespaceForbidden
	case "required":
		return "REQUIRED_FIELD"
	case "envelope":
		return "INVALID_ENVELOPE"
	case "eq":
		switch strings.ToLower(field) {
		case "apiversion", "kind":
			return "INVALID_ENVELOPE"
		}
		return "INVALID_FIELD"
	case "dns-label", "max=200", "read-only", "system-managed":
		return "INVALID_FIELD"
	case "self-parent":
		return "SELF_PARENT"
	case "parent-terminating":
		return "PARENT_TERMINATING"
	case "cross-namespace":
		return "CROSS_NAMESPACE_REFERENCE"
	case "immutable":
		if field == "metadata.namespace" {
			return "IMMUTABLE_NAMESPACE"
		}
		return "IMMUTABLE_NAME"
	}
	if strings.HasPrefix(constraint, "policy/") {
		return "POLICY_DENIED"
	}
	return ReasonValidationFailed
}
