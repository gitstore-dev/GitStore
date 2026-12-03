// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"time"
)

func (d *InstrumentedDatastore) AdmissionReportStore() AdmissionReportStore {
	capable, ok := d.next.(AdmissionReportCapable)
	if !ok {
		return nil
	}
	next := capable.AdmissionReportStore()
	if next == nil {
		return nil
	}
	return &instrumentedAdmissionReportStore{next: next, parent: d}
}

func (d *InstrumentedDatastore) AdmissionReportDiagnostics() AdmissionReportDiagnosticStore {
	capable, ok := d.next.(AdmissionReportDiagnosticsCapable)
	if !ok {
		return nil
	}
	next := capable.AdmissionReportDiagnostics()
	if next == nil {
		return nil
	}
	return &instrumentedAdmissionDiagnostics{next: next, parent: d}
}

type instrumentedAdmissionDiagnostics struct {
	next   AdmissionReportDiagnosticStore
	parent *InstrumentedDatastore
}

func (s *instrumentedAdmissionDiagnostics) CompleteAdmissionReport(ctx context.Context, uid, expected string, status AdmissionReportResolved, input AdmissionDiagnosticBatch) (*AdmissionReport, error) {
	start := time.Now()
	r, err := s.next.CompleteAdmissionReport(ctx, uid, expected, status, input)
	s.parent.observe("CompleteAdmissionReport", start, err)
	return r, err
}
func (s *instrumentedAdmissionDiagnostics) GetAdmissionDiagnosticPage(ctx context.Context, uid, digest string, page int) (*AdmissionDiagnosticPage, error) {
	start := time.Now()
	r, err := s.next.GetAdmissionDiagnosticPage(ctx, uid, digest, page)
	s.parent.observe("GetAdmissionDiagnosticPage", start, err)
	return r, err
}

type instrumentedAdmissionReportStore struct {
	next   AdmissionReportStore
	parent *InstrumentedDatastore
}

func (s *instrumentedAdmissionReportStore) CreateAdmissionReport(ctx context.Context, r *AdmissionReport) error {
	start := time.Now()
	err := s.next.CreateAdmissionReport(ctx, r)
	s.parent.observe("CreateAdmissionReport", start, err)
	return err
}
func (s *instrumentedAdmissionReportStore) GetAdmissionReport(ctx context.Context, uid string) (*AdmissionReport, error) {
	start := time.Now()
	r, err := s.next.GetAdmissionReport(ctx, uid)
	s.parent.observe("GetAdmissionReport", start, err)
	return r, err
}
func (s *instrumentedAdmissionReportStore) UpdateAdmissionReportStatus(ctx context.Context, uid, expected string, status AdmissionReportResolved) (*AdmissionReport, error) {
	start := time.Now()
	r, err := s.next.UpdateAdmissionReportStatus(ctx, uid, expected, status)
	s.parent.observe("UpdateAdmissionReportStatus", start, err)
	return r, err
}
