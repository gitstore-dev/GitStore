// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
)

// Only the authoritative summary discriminator enters the shared journal.
// Finding/input/control rows never become report events or finding payloads.
func admissionReportCDCChanges(stream string, change scyllacdc.Change) ([]watchjournal.Change, error) {
	if len(change.Delta) > 0 && len(change.PreImage) == 0 && len(change.PostImage) == 0 {
		return nil, datastore.ErrNamespaceWatchDiscontinuity
	}
	decode := func(rows []*scyllacdc.ChangeRow, discriminator string) (*datastore.AdmissionReport, []byte, error) {
		if len(rows) > catalogCDCMaxRowsPerChange {
			return nil, nil, datastore.ErrNamespaceWatchDiscontinuity
		}
		var report *datastore.AdmissionReport
		var raw []byte
		for _, row := range rows {
			if row == nil {
				return nil, nil, datastore.ErrNamespaceWatchDiscontinuity
			}
			var kind, uid string
			assignCDC(row, "row_kind", &kind)
			if kind == "" {
				return nil, nil, datastore.ErrNamespaceWatchDiscontinuity
			}
			if kind != discriminator {
				continue
			}
			if report != nil {
				return nil, nil, datastore.ErrNamespaceWatchDiscontinuity
			}
			assignCDC(row, "uid", &uid)
			assignCDC(row, "payload", &raw)
			// Expired/null cells are absence, not an empty report image.
			if len(raw) == 0 {
				continue
			}
			var r datastore.AdmissionReport
			if len(raw) > datastore.MaxAdmissionReportBytes || json.Unmarshal(raw, &r) != nil || r.UID != uid || datastore.ValidateAdmissionReport(&r) != nil {
				return nil, nil, fmt.Errorf("%w: invalid AdmissionReport summary image", datastore.ErrNamespaceWatchDiscontinuity)
			}
			report = &r
		}
		return report, raw, nil
	}
	before, old, err := decode(change.PreImage, "summary")
	if err != nil {
		return nil, err
	}
	after, current, err := decode(change.PostImage, "summary")
	if err != nil {
		return nil, err
	}
	if before == nil && after == nil {
		expiry, raw, err := decode(change.PreImage, "expiry")
		if err != nil {
			return nil, err
		}
		remaining, _, err := decode(change.PostImage, "expiry")
		if err != nil {
			return nil, err
		}
		if expiry == nil || remaining != nil {
			return nil, nil
		}
		if expiry.Status.State != "COMPLETED" || !datastore.AdmissionReportExpired(expiry, change.Time.Time()) {
			return nil, datastore.ErrNamespaceWatchDiscontinuity
		}
		before, old = expiry, raw
	}
	if before != nil && after != nil && (!datastore.SameAdmissionReportCreation(before, after)) {
		return nil, datastore.ErrNamespaceWatchDiscontinuity
	}
	if bytes.Equal(old, current) {
		return nil, nil
	}
	r := after
	if r == nil {
		r = before
	}
	return []watchjournal.Change{{Kind: "AdmissionReport", Namespace: r.Namespace, Name: r.Name, Before: old, After: current, DeletionPayload: old, StreamID: stream, Position: change.Time.Bytes(), At: change.Time.Time().UTC(), DeduplicationKey: "AdmissionReport:" + stream + ":" + change.Time.String() + ":" + r.UID}}, nil
}
