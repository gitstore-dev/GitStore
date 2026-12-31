// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const (
	serviceAccountProjectionMaxPageSize = 256
	serviceAccountProjectionMaxCursor   = 32 << 10
	serviceAccountProjectionQuery       = "service-account-names-v1"
	serviceAccountProjectionStateID     = "service-account-listing-repair/v1"
	serviceAccountProjectionEncodedB64  = 4 * ((serviceAccountProjectionMaxCursor + 2) / 3)
)

type serviceAccountProjectionDiscoveryState struct {
	Version     string
	Page        []byte
	Keyspace    string
	Partitioner string
	PageSize    int
}

type serviceAccountProjectionDiscoveryEnvelope struct {
	Format      int    `json:"format"`
	Keyspace    string `json:"keyspace"`
	Query       string `json:"query"`
	Partitioner string `json:"partitioner"`
	PageSize    int    `json:"page_size"`
	Cursor      []byte `json:"cursor"`
}

type serviceAccountProjectionDiscoveryBackend interface {
	loadServiceAccountProjectionDiscovery(context.Context, int) (serviceAccountProjectionDiscoveryState, error)
	readServiceAccountProjectionAuthorityPage(context.Context, []byte, int) ([]string, []byte, error)
	reconcileServiceAccountProjectionAuthority(context.Context, string) (bool, error)
	saveServiceAccountProjectionDiscovery(context.Context, serviceAccountProjectionDiscoveryState, []byte) (bool, error)
}

func (s *scyllaDatastore) ServiceAccountProjectionMaintenanceStore() datastore.ServiceAccountProjectionMaintenanceStore {
	return s
}

func (s *scyllaDatastore) MaintainServiceAccountProjections(ctx context.Context, pageSize int) (datastore.ServiceAccountProjectionMaintenanceResult, error) {
	return maintainServiceAccountProjectionDiscovery(ctx, s, pageSize)
}

type serviceAccountProjectionMaintenanceError struct {
	cause   error
	rewound bool
}

// Driver errors may contain opaque paging state; preserve classification without
// exposing their text or permitting unrelated errors to claim a rewind.
func (e serviceAccountProjectionMaintenanceError) Error() string {
	if e.rewound {
		return "ServiceAccount discovery cursor was reset; the full authority scan is restarting"
	}
	return "ServiceAccount projection maintenance failed"
}

func (e serviceAccountProjectionMaintenanceError) Is(target error) bool {
	if target == datastore.ErrServiceAccountProjectionCursorRewound {
		return e.rewound
	}
	if target == datastore.ErrServiceAccountProjectionPermissionDenied || target == datastore.ErrServiceAccountProjectionIncompatibleState {
		return errors.Is(e.cause, target) || serviceAccountProjectionDriverErrorIs(e.cause, target)
	}
	return errors.Is(e.cause, target)
}

// Only server protocol codes and narrowly recognized schema diagnostics are
// evidence; arbitrary errors and generic INVALID responses are not.
func serviceAccountProjectionDriverErrorIs(err, target error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if serviceAccountProjectionDriverErrorIs(cause, target) {
				return true
			}
		}
		return false
	}
	if cause := errors.Unwrap(err); cause != nil && serviceAccountProjectionDriverErrorIs(cause, target) {
		return true
	}
	if target == datastore.ErrServiceAccountProjectionIncompatibleState {
		if _, ok := err.(gocql.UnmarshalError); ok {
			return true
		}
		if _, ok := err.(*gocql.UnmarshalError); ok {
			return true
		}
	}
	protocolErr, ok := err.(interface {
		GetCode() int
		GetMessage() string
	})
	if !ok {
		return false
	}
	if target == datastore.ErrServiceAccountProjectionPermissionDenied {
		return protocolErr.GetCode() == gocql.ErrCodeUnauthorized
	}
	if target != datastore.ErrServiceAccountProjectionIncompatibleState || protocolErr.GetCode() != gocql.ErrCodeInvalid {
		return false
	}
	message := strings.ToLower(protocolErr.GetMessage())
	for _, prefix := range []string{
		"unconfigured table ", "unconfigured columnfamily ", "undefined column name ",
		"undefined name ", "unknown identifier ", "unknown column ",
	} {
		if strings.HasPrefix(message, prefix) {
			return true
		}
	}
	return strings.HasPrefix(message, "keyspace ") && strings.HasSuffix(message, " does not exist")
}

func incompatibleServiceAccountProjectionState() error {
	return errors.Join(datastore.ErrServiceAccountProjectionIncompatibleState, datastore.ErrRepairRequired)
}

func (e serviceAccountProjectionMaintenanceError) As(target any) bool {
	return errors.As(e.cause, target)
}

func maintainServiceAccountProjectionDiscovery(ctx context.Context, backend serviceAccountProjectionDiscoveryBackend, pageSize int) (result datastore.ServiceAccountProjectionMaintenanceResult, returnedErr error) {
	var rewound bool
	defer func() {
		if returnedErr != nil {
			returnedErr = serviceAccountProjectionMaintenanceError{cause: returnedErr, rewound: rewound}
		}
	}()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if pageSize < 1 || pageSize > serviceAccountProjectionMaxPageSize {
		return result, datastore.ErrInvalidArgument
	}
	state, err := backend.loadServiceAccountProjectionDiscovery(ctx, pageSize)
	if err != nil {
		return result, err
	}
	if !validServiceAccountProjectionVersion(state.Version) || len(state.Page) > serviceAccountProjectionMaxCursor {
		return result, incompatibleServiceAccountProjectionState()
	}
	names, next, err := backend.readServiceAccountProjectionAuthorityPage(ctx, state.Page, pageSize)
	if err != nil {
		if !isInvalidServiceAccountProjectionCursor(err, state.Page) {
			return result, err
		}
		result, err = resetServiceAccountProjectionCursor(ctx, backend, state, pageSize, result)
		rewound = result.ProgressSaved && err == datastore.ErrServiceAccountProjectionCursorRewound
		return result, err
	}
	if len(names) > pageSize || len(next) > serviceAccountProjectionMaxCursor {
		return result, incompatibleServiceAccountProjectionState()
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result.Scanned++
		if name == "" {
			result.Conflicts++
			continue
		}
		repaired, err := backend.reconcileServiceAccountProjectionAuthority(ctx, name)
		if err != nil && (errors.Is(err, datastore.ErrServiceAccountProjectionIncompatibleState) ||
			errors.Is(err, datastore.ErrServiceAccountProjectionPermissionDenied) ||
			serviceAccountProjectionDriverErrorIs(err, datastore.ErrServiceAccountProjectionIncompatibleState) ||
			serviceAccountProjectionDriverErrorIs(err, datastore.ErrServiceAccountProjectionPermissionDenied)) {
			return result, err
		}
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrAlreadyExists) ||
			errors.Is(err, datastore.ErrRepairRequired) || errors.Is(err, datastore.ErrInvalidArgument) {
			result.Conflicts++
			continue
		}
		if err != nil {
			return result, fmt.Errorf("repair ServiceAccount enrollment %q: %w", name, err)
		}
		if repaired {
			result.Repaired++
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	applied, saveErr := backend.saveServiceAccountProjectionDiscovery(ctx, state, next)
	if saveErr != nil {
		return reconcileAmbiguousServiceAccountProjectionSave(ctx, backend, pageSize, result, saveErr)
	}
	if !applied {
		_, err := backend.loadServiceAccountProjectionDiscovery(ctx, pageSize)
		return result, err
	}
	result.ProgressSaved = true
	result.Complete = len(next) == 0
	return result, nil
}

func resetServiceAccountProjectionCursor(ctx context.Context, backend serviceAccountProjectionDiscoveryBackend, state serviceAccountProjectionDiscoveryState, pageSize int, result datastore.ServiceAccountProjectionMaintenanceResult) (datastore.ServiceAccountProjectionMaintenanceResult, error) {
	applied, err := backend.saveServiceAccountProjectionDiscovery(ctx, state, nil)
	if err != nil {
		return reconcileAmbiguousServiceAccountProjectionReset(ctx, backend, pageSize, result, err)
	}
	if !applied {
		_, err := backend.loadServiceAccountProjectionDiscovery(ctx, pageSize)
		return result, err
	}
	result.ProgressSaved = true
	return result, datastore.ErrServiceAccountProjectionCursorRewound
}

func reconcileAmbiguousServiceAccountProjectionSave(ctx context.Context, backend serviceAccountProjectionDiscoveryBackend, pageSize int, result datastore.ServiceAccountProjectionMaintenanceResult, writeErr error) (datastore.ServiceAccountProjectionMaintenanceResult, error) {
	_, reloadErr := backend.loadServiceAccountProjectionDiscovery(ctx, pageSize)
	if reloadErr != nil {
		return result, errors.Join(writeErr, fmt.Errorf("reload ServiceAccount discovery progress after ambiguous write: %w", reloadErr))
	}
	// A matching cursor and changed version may belong to another writer.
	return result, writeErr
}

func reconcileAmbiguousServiceAccountProjectionReset(ctx context.Context, backend serviceAccountProjectionDiscoveryBackend, pageSize int, result datastore.ServiceAccountProjectionMaintenanceResult, writeErr error) (datastore.ServiceAccountProjectionMaintenanceResult, error) {
	_, reloadErr := backend.loadServiceAccountProjectionDiscovery(ctx, pageSize)
	if reloadErr != nil {
		return result, errors.Join(writeErr, fmt.Errorf("reload ServiceAccount discovery progress after ambiguous reset: %w", reloadErr))
	}
	return result, writeErr
}

func isInvalidServiceAccountProjectionCursor(err error, cursor []byte) bool {
	if len(cursor) == 0 {
		return false
	}
	var protocolError interface {
		GetCode() int
		GetMessage() string
	}
	return errors.As(err, &protocolError) &&
		(protocolError.GetCode() == gocql.ErrCodeProtocol || protocolError.GetCode() == gocql.ErrCodeInvalid) &&
		strings.Contains(strings.ToLower(protocolError.GetMessage()), "paging state")
}

func validServiceAccountProjectionVersion(version string) bool {
	id, err := uuid.Parse(version)
	return err == nil && id != uuid.Nil && id.String() == version
}

func encodeServiceAccountProjectionDiscoveryEnvelope(envelope serviceAccountProjectionDiscoveryEnvelope) ([]byte, error) {
	if !validServiceAccountProjectionEnvelopeMetadata(envelope) || len(envelope.Cursor) > serviceAccountProjectionMaxCursor {
		return nil, incompatibleServiceAccountProjectionState()
	}
	if envelope.Cursor == nil {
		envelope.Cursor = []byte{}
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	if len(raw) > serviceAccountProjectionEnvelopeLimit(envelope) {
		return nil, incompatibleServiceAccountProjectionState()
	}
	return raw, nil
}

func decodeServiceAccountProjectionDiscoveryEnvelope(raw []byte, keyspace, partitioner string, pageSize int) (serviceAccountProjectionDiscoveryEnvelope, error) {
	var envelope serviceAccountProjectionDiscoveryEnvelope
	expected := serviceAccountProjectionDiscoveryEnvelope{
		Format: 1, Keyspace: keyspace, Query: serviceAccountProjectionQuery,
		Partitioner: partitioner, PageSize: pageSize,
	}
	if !validServiceAccountProjectionEnvelopeMetadata(expected) ||
		len(raw) > serviceAccountProjectionEnvelopeLimit(expected) ||
		!hasExactServiceAccountProjectionEnvelopeFields(raw) {
		return envelope, incompatibleServiceAccountProjectionState()
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		return serviceAccountProjectionDiscoveryEnvelope{}, incompatibleServiceAccountProjectionState()
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) ||
		envelope.Format != expected.Format || envelope.Keyspace != expected.Keyspace ||
		envelope.Query != expected.Query || envelope.Partitioner != expected.Partitioner ||
		envelope.PageSize != expected.PageSize || len(envelope.Cursor) > serviceAccountProjectionMaxCursor ||
		!validServiceAccountProjectionEnvelopeMetadata(envelope) {
		return serviceAccountProjectionDiscoveryEnvelope{}, incompatibleServiceAccountProjectionState()
	}
	return envelope, nil
}

func hasExactServiceAccountProjectionEnvelopeFields(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	expected := map[string]struct{}{
		"format": {}, "keyspace": {}, "query": {}, "partitioner": {}, "page_size": {}, "cursor": {},
	}
	seen := make(map[string]struct{}, len(expected))
	for decoder.More() {
		token, err = decoder.Token()
		field, ok := token.(string)
		if err != nil || !ok {
			return false
		}
		if _, ok := expected[field]; !ok {
			return false
		}
		if _, duplicate := seen[field]; duplicate {
			return false
		}
		seen[field] = struct{}{}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return false
		}
		if field == "cursor" && !bytes.HasPrefix(bytes.TrimSpace(value), []byte(`"`)) {
			return false
		}
	}
	token, err = decoder.Token()
	if err != nil || token != json.Delim('}') || len(seen) != len(expected) {
		return false
	}
	return errors.Is(decoder.Decode(new(any)), io.EOF)
}

func validServiceAccountProjectionEnvelopeMetadata(envelope serviceAccountProjectionDiscoveryEnvelope) bool {
	return envelope.Format == 1 && envelope.Keyspace != "" && len(envelope.Keyspace) <= 256 &&
		utf8.ValidString(envelope.Keyspace) && envelope.Query == serviceAccountProjectionQuery &&
		envelope.Partitioner != "" && len(envelope.Partitioner) <= 512 &&
		utf8.ValidString(envelope.Partitioner) && envelope.PageSize >= 1 &&
		envelope.PageSize <= serviceAccountProjectionMaxPageSize
}

func serviceAccountProjectionEnvelopeLimit(envelope serviceAccountProjectionDiscoveryEnvelope) int {
	metadata := envelope
	metadata.Cursor = []byte{}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return 0
	}
	return len(raw) + serviceAccountProjectionEncodedB64
}

func (s *scyllaDatastore) loadServiceAccountProjectionDiscovery(ctx context.Context, pageSize int) (serviceAccountProjectionDiscoveryState, error) {
	var partitioner string
	if err := s.session.Session.Query("SELECT partitioner FROM system.local").
		WithContext(ctx).Consistency(gocql.One).Scan(&partitioner); err != nil {
		return serviceAccountProjectionDiscoveryState{}, err
	}
	if partitioner == "" {
		return serviceAccountProjectionDiscoveryState{}, incompatibleServiceAccountProjectionState()
	}
	var ambiguousInitErr error
	for attempt := 0; attempt < 3; attempt++ {
		var version string
		var raw []byte
		err := s.session.Session.Query(
			"SELECT version,paging_state FROM admission_discovery_states_by_id WHERE id=?",
			serviceAccountProjectionStateID,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &raw)
		if err == nil {
			envelope, decodeErr := decodeServiceAccountProjectionDiscoveryEnvelope(raw, s.keyspace, partitioner, pageSize)
			if decodeErr != nil || !validServiceAccountProjectionVersion(version) {
				return serviceAccountProjectionDiscoveryState{}, incompatibleServiceAccountProjectionState()
			}
			return serviceAccountProjectionDiscoveryState{
				Version: version, Page: envelope.Cursor, Keyspace: envelope.Keyspace,
				Partitioner: envelope.Partitioner, PageSize: envelope.PageSize,
			}, nil
		}
		if !errors.Is(err, gocql.ErrNotFound) {
			return serviceAccountProjectionDiscoveryState{}, err
		}
		if ambiguousInitErr != nil {
			return serviceAccountProjectionDiscoveryState{}, ambiguousInitErr
		}
		version = uuid.NewString()
		raw, err = encodeServiceAccountProjectionDiscoveryEnvelope(serviceAccountProjectionDiscoveryEnvelope{
			Format: 1, Keyspace: s.keyspace, Query: serviceAccountProjectionQuery,
			Partitioner: partitioner, PageSize: pageSize,
		})
		if err != nil {
			return serviceAccountProjectionDiscoveryState{}, err
		}
		applied, err := s.session.Session.Query(
			"INSERT INTO admission_discovery_states_by_id (id,version,paging_state) VALUES (?,?,?) IF NOT EXISTS",
			serviceAccountProjectionStateID, version, raw,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			ambiguousInitErr = err
			continue
		}
		if !applied {
			continue
		}
		return serviceAccountProjectionDiscoveryState{
			Version: version, Keyspace: s.keyspace, Partitioner: partitioner, PageSize: pageSize,
		}, nil
	}
	return serviceAccountProjectionDiscoveryState{}, datastore.ErrConflict
}

func (s *scyllaDatastore) readServiceAccountProjectionAuthorityPage(ctx context.Context, page []byte, pageSize int) ([]string, []byte, error) {
	iter := s.session.Session.Query("SELECT name FROM service_accounts_by_cluster_name").
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(pageSize).PageState(page).Prefetch(0).Iter()
	names := make([]string, 0, pageSize)
	var name string
	for iter.Scan(&name) {
		names = append(names, name)
		if len(names) > pageSize {
			_ = iter.Close()
			return nil, nil, incompatibleServiceAccountProjectionState()
		}
	}
	next := append([]byte(nil), iter.PageState()...)
	err := iter.Close()
	return names, next, err
}

func (s *scyllaDatastore) reconcileServiceAccountProjectionAuthority(ctx context.Context, name string) (bool, error) {
	row, err := s.serviceAccountAuthority(ctx, name)
	if errors.Is(err, gocql.ErrNotFound) || errors.Is(err, datastore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.repairServiceAccountEnrollmentProjection(ctx, row)
}

func (s *scyllaDatastore) saveServiceAccountProjectionDiscovery(ctx context.Context, state serviceAccountProjectionDiscoveryState, next []byte) (bool, error) {
	raw, err := encodeServiceAccountProjectionDiscoveryEnvelope(serviceAccountProjectionDiscoveryEnvelope{
		Format: 1, Keyspace: state.Keyspace, Query: serviceAccountProjectionQuery,
		Partitioner: state.Partitioner, PageSize: state.PageSize, Cursor: next,
	})
	if err != nil {
		return false, err
	}
	return s.session.Session.Query(
		"UPDATE admission_discovery_states_by_id SET version=?,paging_state=? WHERE id=? IF version=?",
		uuid.NewString(), raw, serviceAccountProjectionStateID, state.Version,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
}

var _ datastore.ServiceAccountProjectionMaintenanceCapable = (*scyllaDatastore)(nil)
