// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/admission/diagnostic"
)

const (
	MaxAdmissionDiagnostics      = 1000
	MaxAdmissionDiagnosticBytes  = 8 << 10
	MaxAdmissionDiagnosticsBytes = 1 << 20
	AdmissionDiagnosticPageItems = 16
	AdmissionDiagnosticPageBytes = 64 << 10
	MaxAdmissionDiagnosticPages  = 64
	// Seal-to-publication is bounded so pages never expire before the report.
	AdmissionDiagnosticSealWindow = 5 * time.Minute
)

var ErrDiagnosticSnapshotExpired = errors.New("datastore: diagnostic snapshot expired or unavailable")

func ValidateAdmissionDiagnosticLookup(uid, digest string, number int) error {
	if ValidateAdmissionReportUID(uid) != nil || !reportHex(digest, 32) || number < 0 || number >= MaxAdmissionDiagnosticPages {
		return ErrInvalidArgument
	}
	return nil
}

type AdmissionReportDiagnosticsCapable interface {
	AdmissionReportDiagnostics() AdmissionReportDiagnosticStore
}
type AdmissionReportDiagnosticStore interface {
	// CompleteAdmissionReport stages one immutable terminal snapshot before the
	// report CAS. Identical retries may resume staging or recover a lost response.
	CompleteAdmissionReport(context.Context, string, string, AdmissionReportResolved, AdmissionDiagnosticBatch) (*AdmissionReport, error)
	GetAdmissionDiagnosticPage(context.Context, string, string, int) (*AdmissionDiagnosticPage, error)
}

type AdmissionDiagnosticBatch struct {
	Findings   []diagnostic.Diagnostic `json:"findings"`
	Known      int64                   `json:"known"`
	Omitted    int64                   `json:"omitted"`
	Failures   int64                   `json:"failures"`
	Incomplete bool                    `json:"incomplete"`
}

// AdmissionDiagnosticCollector retains a deterministic prefix of producer-
// sanitized findings. Omit counts findings deliberately excluded from storage.
// It is producer-owned and not safe for concurrent calls.
type AdmissionDiagnosticCollector struct {
	batch                       AdmissionDiagnosticBatch
	bytes                       int
	truncated                   bool
	pages, pageItems, pageBytes int
}

func validDiagnosticLevel(level diagnostic.DiagnosticLevel) bool {
	return level == diagnostic.LevelFailure || level == diagnostic.LevelWarning || level == diagnostic.LevelNotice
}
func ValidateAdmissionDiagnostic(d diagnostic.Diagnostic) error {
	if !reportText(d.Reason, 128) || d.Message == "" || len(d.Message) > 4096 || len(d.File) > 2048 || len(d.Field) > 2048 || !utf8.ValidString(d.Message) || !utf8.ValidString(d.File) || !utf8.ValidString(d.Field) || !validDiagnosticLevel(d.Level) {
		return ErrInvalidArgument
	}
	if (d.File != "" && !diagnostic.ValidFile(d.File)) || (d.Region != nil && (d.File == "" || !d.Region.Valid())) {
		return ErrInvalidArgument
	}
	encoded, err := json.Marshal(d)
	if err != nil || len(encoded) > MaxAdmissionDiagnosticBytes {
		return ErrInvalidArgument
	}
	return nil
}
func (c *AdmissionDiagnosticCollector) count(level diagnostic.DiagnosticLevel) error {
	if !validDiagnosticLevel(level) || c.batch.Known == math.MaxInt64 {
		return ErrInvalidArgument
	}
	c.batch.Known++
	if level == diagnostic.LevelFailure {
		c.batch.Failures++
	}
	return nil
}
func (c *AdmissionDiagnosticCollector) Add(d diagnostic.Diagnostic) error {
	d = d.Normalized()
	if err := ValidateAdmissionDiagnostic(d); err != nil {
		return err
	}
	if err := c.count(d.Level); err != nil {
		return err
	}
	encoded, _ := json.Marshal(d)
	newPage := c.pages == 0 || c.pageItems == AdmissionDiagnosticPageItems || c.pageBytes+len(encoded) > AdmissionDiagnosticPageBytes
	if c.truncated || len(c.batch.Findings) == MaxAdmissionDiagnostics || c.bytes+len(encoded) > MaxAdmissionDiagnosticsBytes || (newPage && c.pages == MaxAdmissionDiagnosticPages) {
		c.truncated = true
		c.batch.Omitted++
		return nil
	}
	if newPage {
		c.pages++
		c.pageItems = 0
		c.pageBytes = 0
	}
	c.pageItems++
	c.pageBytes += len(encoded)
	c.batch.Findings = append(c.batch.Findings, d)
	c.bytes += len(encoded)
	return nil
}
func (c *AdmissionDiagnosticCollector) Omit(level diagnostic.DiagnosticLevel) error {
	if err := c.count(level); err != nil {
		return err
	}
	c.batch.Omitted++
	return nil
}
func (c *AdmissionDiagnosticCollector) Result(incomplete bool) AdmissionDiagnosticBatch {
	out := c.batch
	out.Findings = diagnostic.CloneAll(out.Findings)
	out.Incomplete = incomplete
	return out
}

type AdmissionDiagnosticPageDescriptor struct {
	Count int    `json:"count"`
	Bytes int    `json:"bytes"`
	Hash  string `json:"hash"`
}
type AdmissionDiagnosticManifest struct {
	Version          int                                 `json:"version"`
	ReportUID        string                              `json:"reportUid"`
	IdentityDigest   string                              `json:"identityDigest"`
	Digest           string                              `json:"digest"`
	CompletionDigest string                              `json:"completionDigest"`
	SealedAt         time.Time                           `json:"sealedAt"`
	ExpiresAt        time.Time                           `json:"expiresAt"`
	Known            int64                               `json:"known"`
	Retained         int                                 `json:"retained"`
	Omitted          int64                               `json:"omitted"`
	Failures         int64                               `json:"failures"`
	Incomplete       bool                                `json:"incomplete"`
	Pages            []AdmissionDiagnosticPageDescriptor `json:"pages"`
}
type AdmissionDiagnosticPage struct {
	ReportUID string                  `json:"reportUid"`
	Snapshot  string                  `json:"snapshot"`
	Number    int                     `json:"number"`
	Findings  []diagnostic.Diagnostic `json:"findings"`
	ExpiresAt time.Time               `json:"expiresAt"`
}
type AdmissionDiagnosticSnapshot struct {
	UID      string
	Manifest AdmissionDiagnosticManifest
	Pages    []AdmissionDiagnosticPage
}

func diagnosticHash(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(append([]byte("gitstore:admission-diagnostics:v1\x00"), b...))
	return hex.EncodeToString(sum[:])
}
func AdmissionDiagnosticCompletionDigest(status AdmissionReportResolved) string {
	started := ""
	if status.StartedAt != nil {
		started = status.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	c := status.Counts
	return diagnosticHash(struct {
		Conclusion, Summary, AcceptedAt, StartedAt                   string
		Planned, Accepted, NoOp, Denied, Failed, Skipped, Unresolved int64
	}{status.Conclusion, status.Summary, status.AcceptedAt.UTC().Format(time.RFC3339Nano), started, c.Planned, c.Accepted, c.NoOp, c.Denied, c.Failed, c.Skipped, c.Unresolved})
}
func diagnosticManifestDigest(m AdmissionDiagnosticManifest) string {
	m.Digest = ""
	m.SealedAt = time.Time{}
	m.ExpiresAt = time.Time{}
	return diagnosticHash(m)
}
func DiagnosticPageDescriptor(findings []diagnostic.Diagnostic) (AdmissionDiagnosticPageDescriptor, error) {
	d := AdmissionDiagnosticPageDescriptor{Count: len(findings), Hash: diagnosticHash(findings)}
	if len(findings) == 0 || len(findings) > AdmissionDiagnosticPageItems {
		return d, ErrInvalidArgument
	}
	for _, f := range findings {
		if err := ValidateAdmissionDiagnostic(f); err != nil {
			return d, err
		}
		b, _ := json.Marshal(f)
		d.Bytes += len(b)
	}
	if d.Bytes > AdmissionDiagnosticPageBytes {
		return d, ErrInvalidArgument
	}
	return d, nil
}

func PrepareAdmissionDiagnostics(r *AdmissionReport, status AdmissionReportResolved, input AdmissionDiagnosticBatch, now time.Time) (*AdmissionDiagnosticSnapshot, error) {
	if err := ValidateAdmissionReport(r); err != nil {
		return nil, err
	}
	if status.State != "COMPLETED" || input.Known < 0 || input.Omitted < 0 || input.Omitted > input.Known || input.Failures < 0 || input.Failures > input.Known || len(input.Findings) > MaxAdmissionDiagnostics || int64(len(input.Findings)) != input.Known-input.Omitted {
		return nil, ErrInvalidArgument
	}
	if status.Conclusion == "SUCCESS" && (input.Incomplete || input.Failures > 0) {
		return nil, ErrInvalidArgument
	}
	now = now.UTC().Truncate(time.Millisecond)
	if now.Before(r.CreationTimestamp) {
		return nil, ErrInvalidArgument
	}
	m := AdmissionDiagnosticManifest{Version: 1, ReportUID: r.UID, IdentityDigest: r.IdentityDigest, CompletionDigest: AdmissionDiagnosticCompletionDigest(status), SealedAt: now, ExpiresAt: now.Add(AdmissionReportRetention + AdmissionDiagnosticSealWindow), Known: input.Known, Retained: len(input.Findings), Omitted: input.Omitted, Failures: input.Failures, Incomplete: input.Incomplete, Pages: []AdmissionDiagnosticPageDescriptor{}}
	out := &AdmissionDiagnosticSnapshot{UID: r.UID, Manifest: m}
	total, failures := 0, int64(0)
	for _, f := range input.Findings {
		f = f.Normalized()
		if err := ValidateAdmissionDiagnostic(f); err != nil {
			return nil, err
		}
		b, _ := json.Marshal(f)
		total += len(b)
		if total > MaxAdmissionDiagnosticsBytes {
			return nil, ErrInvalidArgument
		}
		if f.Level == diagnostic.LevelFailure {
			failures++
		}
		if len(out.Pages) == 0 || len(out.Pages[len(out.Pages)-1].Findings) == AdmissionDiagnosticPageItems || out.Manifest.Pages[len(out.Pages)-1].Bytes+len(b) > AdmissionDiagnosticPageBytes {
			out.Pages = append(out.Pages, AdmissionDiagnosticPage{ReportUID: r.UID, Number: len(out.Pages), ExpiresAt: m.ExpiresAt})
			out.Manifest.Pages = append(out.Manifest.Pages, AdmissionDiagnosticPageDescriptor{})
		}
		i := len(out.Pages) - 1
		out.Pages[i].Findings = append(out.Pages[i].Findings, f)
		descriptor, _ := DiagnosticPageDescriptor(out.Pages[i].Findings)
		out.Manifest.Pages[i] = descriptor
	}
	if failures > input.Failures || input.Failures-failures > input.Omitted || len(out.Pages) > MaxAdmissionDiagnosticPages {
		return nil, ErrInvalidArgument
	}
	out.Manifest.Digest = diagnosticManifestDigest(out.Manifest)
	for i := range out.Pages {
		out.Pages[i].Snapshot = out.Manifest.Digest
	}
	return out, nil
}

func ValidateAdmissionDiagnosticManifest(r *AdmissionReport, m *AdmissionDiagnosticManifest) error {
	if r == nil || m == nil || m.Version != 1 || m.ReportUID != r.UID || m.IdentityDigest != r.IdentityDigest || !reportHex(m.Digest, 32) || !reportHex(m.CompletionDigest, 32) || m.Digest != diagnosticManifestDigest(*m) || m.SealedAt.Before(r.CreationTimestamp) || !m.ExpiresAt.Equal(m.SealedAt.Add(AdmissionReportRetention+AdmissionDiagnosticSealWindow)) || len(m.Pages) > MaxAdmissionDiagnosticPages || m.Retained < 0 || m.Retained > MaxAdmissionDiagnostics || m.Known < 0 || m.Omitted < 0 || m.Omitted > m.Known || int64(m.Retained) != m.Known-m.Omitted || m.Failures < 0 || m.Failures > m.Known {
		return ErrInvalidArgument
	}
	total, count := 0, 0
	for _, p := range m.Pages {
		if p.Count < 1 || p.Count > AdmissionDiagnosticPageItems || p.Bytes < 1 || p.Bytes > AdmissionDiagnosticPageBytes || !reportHex(p.Hash, 32) {
			return ErrInvalidArgument
		}
		total += p.Bytes
		count += p.Count
	}
	if total > MaxAdmissionDiagnosticsBytes || count != m.Retained {
		return ErrInvalidArgument
	}
	return nil
}
func CloneAdmissionDiagnosticManifest(m *AdmissionDiagnosticManifest) *AdmissionDiagnosticManifest {
	if m == nil {
		return nil
	}
	out := *m
	out.Pages = slices.Clone(m.Pages)
	return &out
}
func CloneAdmissionDiagnosticPage(p *AdmissionDiagnosticPage) *AdmissionDiagnosticPage {
	if p == nil {
		return nil
	}
	out := *p
	out.Findings = diagnostic.CloneAll(p.Findings)
	return &out
}
func CloneAdmissionDiagnosticSnapshot(s *AdmissionDiagnosticSnapshot) *AdmissionDiagnosticSnapshot {
	if s == nil {
		return nil
	}
	out := *s
	out.Manifest = *CloneAdmissionDiagnosticManifest(&s.Manifest)
	out.Pages = make([]AdmissionDiagnosticPage, len(s.Pages))
	for i := range s.Pages {
		out.Pages[i] = *CloneAdmissionDiagnosticPage(&s.Pages[i])
	}
	return &out
}
func ValidateAdmissionDiagnosticPage(p *AdmissionDiagnosticPage, m *AdmissionDiagnosticManifest) error {
	if p == nil || m == nil || p.ReportUID != m.ReportUID || p.Snapshot != m.Digest || p.Number < 0 || p.Number >= len(m.Pages) || !p.ExpiresAt.Equal(m.ExpiresAt) {
		return ErrInvalidArgument
	}
	d, err := DiagnosticPageDescriptor(p.Findings)
	if err != nil || d != m.Pages[p.Number] {
		return ErrInvalidArgument
	}
	return nil
}

func AttachAdmissionDiagnostics(old *AdmissionReport, expected string, status AdmissionReportResolved, m AdmissionDiagnosticManifest, now time.Time) (*AdmissionReport, error) {
	if status.Diagnostics != nil {
		return nil, ErrInvalidArgument
	}
	if err := ValidateAdmissionDiagnosticManifest(old, &m); err != nil {
		return nil, err
	}
	if now.Before(m.SealedAt) || now.After(m.SealedAt.Add(AdmissionDiagnosticSealWindow)) {
		return nil, ErrDiagnosticSnapshotExpired
	}
	if AdmissionDiagnosticCompletionDigest(status) != m.CompletionDigest {
		return nil, ErrConflict
	}
	next, err := AdvanceAdmissionReport(old, expected, status, now)
	if err != nil {
		return nil, err
	}
	next.Status.Diagnostics = CloneAdmissionDiagnosticManifest(&m)
	if err := ValidateAdmissionReport(next); err != nil {
		return nil, err
	}
	return next, nil
}
func AdmissionDiagnosticReplay(r *AdmissionReport, expected string, status AdmissionReportResolved, m *AdmissionDiagnosticManifest) bool {
	version, err := strconv.ParseUint(expected, 10, 64)
	if err != nil || version == math.MaxUint64 || r.ResourceVersion != strconv.FormatUint(version+1, 10) || r.Status.State != "COMPLETED" || r.Status.Diagnostics == nil || m == nil {
		return false
	}
	return r.Status.Diagnostics.Digest == m.Digest && AdmissionDiagnosticCompletionDigest(status) == r.Status.Diagnostics.CompletionDigest && status.AcceptedAt.Equal(r.Status.AcceptedAt) && status.StartedAt != nil && r.Status.StartedAt != nil && status.StartedAt.Equal(*r.Status.StartedAt)
}

// AdmissionDiagnosticPersistence keeps publication ordering common to both
// backends. Seal must atomically create the complete immutable snapshot or
// return the matching existing one; Commit performs the report resource CAS.
type AdmissionDiagnosticPersistence struct {
	Get    func(context.Context, string) (*AdmissionReport, error)
	Seal   func(context.Context, *AdmissionDiagnosticSnapshot) (*AdmissionDiagnosticManifest, error)
	Commit func(context.Context, *AdmissionReport, string) error
}

func CompleteAdmissionReportDiagnostics(ctx context.Context, p AdmissionDiagnosticPersistence, uid, expected string, status AdmissionReportResolved, input AdmissionDiagnosticBatch, replay bool) (*AdmissionReport, error) {
	if p.Get == nil || p.Seal == nil || p.Commit == nil {
		return nil, ErrInvalidArgument
	}
	old, err := p.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if old.Status.State == "COMPLETED" && !replay {
		return nil, ErrConflict
	}
	if status.Diagnostics != nil {
		return nil, ErrInvalidArgument
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	candidate, err := PrepareAdmissionDiagnostics(old, status, input, now)
	if err != nil {
		return nil, err
	}
	if old.Status.State == "COMPLETED" {
		if AdmissionDiagnosticReplay(old, expected, status, &candidate.Manifest) {
			return old, nil
		}
		return nil, ErrConflict
	}
	if _, err := AdvanceAdmissionReport(old, expected, status, now); err != nil {
		return nil, err
	}
	sealed, err := p.Seal(ctx, candidate)
	if err != nil {
		return nil, err
	}
	if sealed == nil || sealed.Digest != candidate.Manifest.Digest {
		return nil, ErrConflict
	}
	next, err := AttachAdmissionDiagnostics(old, expected, status, *sealed, time.Now())
	if err != nil {
		return nil, err
	}
	if err := p.Commit(ctx, next, expected); err != nil {
		return nil, err
	}
	return CloneAdmissionReport(next), nil
}
