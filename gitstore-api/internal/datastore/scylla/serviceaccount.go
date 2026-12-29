// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3/qb"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
)

// serviceAccountRow mirrors the columns of service_accounts_by_cluster_name.
// ServiceAccount is not a git-backed catalog resource (unlike File/Product),
// so it does not carry api_version/kind/labels/annotations/owner_references/
// finalizers/repository_id/spec/body/status — see models.go.
type serviceAccountRow struct {
	EnrollmentComplete bool       `db:"enrollment_complete"`
	EnrollmentToken    gocql.UUID `db:"enrollment_token"`
	CreationTimestamp  time.Time  `db:"creation_timestamp"`
	UID                gocql.UUID `db:"uid"`
	Name               string     `db:"name"`
	Generation         int64      `db:"generation"`
	ResourceVersion    string     `db:"resource_version"`
	CreationActor      string     `db:"creation_actor"`
	UpdateTimestamp    time.Time  `db:"update_timestamp"`
	UpdateActor        string     `db:"update_actor"`
	DeletionTimestamp  *time.Time `db:"deletion_timestamp"`
	Disabled           bool       `db:"disabled"`
	PublicKeys         string     `db:"public_keys"` // JSON-encoded []datastore.ServiceAccountPublicKey
}

type serviceAccountIndexRow struct {
	Name              string     `db:"name"`
	UID               gocql.UUID `db:"uid"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
	EnrollmentToken   gocql.UUID `db:"enrollment_token"`
}

type serviceAccountListingRow struct {
	Name              string     `db:"name"`
	Bucket            string     `db:"bucket"`
	UID               gocql.UUID `db:"uid"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
}

func toServiceAccountRow(sa *datastore.ServiceAccount) (*serviceAccountRow, error) {
	keys, err := json.Marshal(sa.PublicKeys)
	if err != nil {
		return nil, fmt.Errorf("scylla: marshal service account public keys: %w", err)
	}
	return &serviceAccountRow{
		CreationTimestamp: sa.CreationTimestamp.UTC().Truncate(time.Millisecond),
		UID:               mustParseUUID(sa.UID),
		Name:              sa.Name,
		Generation:        sa.Generation,
		ResourceVersion:   sa.ResourceVersion,
		CreationActor:     sa.CreationActor,
		UpdateTimestamp:   sa.UpdateTimestamp,
		UpdateActor:       sa.UpdateActor,
		DeletionTimestamp: sa.DeletionTimestamp,
		Disabled:          sa.Disabled,
		PublicKeys:        string(keys),
	}, nil
}

func fromServiceAccountRow(r *serviceAccountRow) (*datastore.ServiceAccount, error) {
	var keys []datastore.ServiceAccountPublicKey
	if len(r.PublicKeys) > 0 {
		if err := json.Unmarshal([]byte(r.PublicKeys), &keys); err != nil {
			return nil, fmt.Errorf("scylla: unmarshal service account public keys: %w", err)
		}
	}
	return &datastore.ServiceAccount{
		UID:               r.UID.String(),
		Name:              r.Name,
		Disabled:          r.Disabled,
		Generation:        r.Generation,
		ResourceVersion:   r.ResourceVersion,
		CreationTimestamp: r.CreationTimestamp,
		CreationActor:     r.CreationActor,
		UpdateTimestamp:   r.UpdateTimestamp,
		UpdateActor:       r.UpdateActor,
		PublicKeys:        keys,
		DeletionTimestamp: r.DeletionTimestamp,
	}, nil
}

func serviceAccountCDCRow(rows []*scyllacdc.ChangeRow) *serviceAccountRow {
	if len(rows) == 0 || rows[0] == nil {
		return nil
	}
	row := rows[0]
	account := &serviceAccountRow{}
	assignCDC(row, "enrollment_complete", &account.EnrollmentComplete)
	assignCDC(row, "creation_timestamp", &account.CreationTimestamp)
	assignCDC(row, "uid", &account.UID)
	assignCDC(row, "name", &account.Name)
	assignCDC(row, "generation", &account.Generation)
	assignCDC(row, "resource_version", &account.ResourceVersion)
	assignCDC(row, "creation_actor", &account.CreationActor)
	assignCDC(row, "update_timestamp", &account.UpdateTimestamp)
	assignCDC(row, "update_actor", &account.UpdateActor)
	assignCDC(row, "deletion_timestamp", &account.DeletionTimestamp)
	assignCDC(row, "disabled", &account.Disabled)
	assignCDC(row, "public_keys", &account.PublicKeys)
	return account
}

func marshalServiceAccountCDC(row *serviceAccountRow) (json.RawMessage, error) {
	if row == nil || row.UID == (gocql.UUID{}) || row.Name == "" || row.CreationTimestamp.IsZero() {
		return nil, fmt.Errorf("%w: ServiceAccount CDC image has no authoritative identity", datastore.ErrNamespaceWatchDiscontinuity)
	}
	if !row.EnrollmentComplete {
		return nil, nil
	}
	if row.ResourceVersion == "" {
		return nil, fmt.Errorf("%w: ServiceAccount CDC image has no source revision", datastore.ErrNamespaceWatchDiscontinuity)
	}
	account, err := fromServiceAccountRow(row)
	if err != nil {
		return nil, err
	}
	return json.Marshal(account)
}

func (s *scyllaDatastore) CreateServiceAccount(ctx context.Context, sa *datastore.ServiceAccount) error {
	if sa == nil || sa.UID == "" || sa.Name == "" {
		return fmt.Errorf("%w: service account uid and global name are required", datastore.ErrInvalidArgument)
	}
	if _, err := gocql.ParseUUID(sa.UID); err != nil {
		return fmt.Errorf("%w: invalid service account uid", datastore.ErrInvalidArgument)
	}
	if sa.CreationTimestamp.IsZero() {
		sa.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	}
	row, err := toServiceAccountRow(sa)
	if err != nil {
		return err
	}
	row.EnrollmentToken, err = gocql.RandomUUID()
	if err != nil {
		return err
	}
	sa.CreationTimestamp = row.CreationTimestamp
	if err := createServiceAccountEnrollment(ctx, s, row); err != nil {
		return err
	}
	sa.ResourceVersion = row.ResourceVersion
	return nil
}

type serviceAccountCreationStore interface {
	insertServiceAccountAuthority(context.Context, *serviceAccountRow) (bool, error)
	reserveServiceAccountUID(context.Context, *serviceAccountRow) (bool, error)
	serviceAccountUIDReservation(context.Context, gocql.UUID) (*serviceAccountIndexRow, error)
	deleteIncompleteServiceAccountAuthoritative(context.Context, *serviceAccountRow) error
	insertServiceAccountListingProjection(context.Context, *serviceAccountRow) error
	completeServiceAccountEnrollment(context.Context, *serviceAccountRow) error
}

func createServiceAccountEnrollment(ctx context.Context, store serviceAccountCreationStore, row *serviceAccountRow) error {
	// Name is authoritative. Incomplete enrollment is never usable by AuthN.
	applied, err := store.insertServiceAccountAuthority(ctx, row)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrAlreadyExists
	}
	applied, err = store.reserveServiceAccountUID(ctx, row)
	if err != nil {
		return err
	}
	if !applied {
		reservation, err := store.serviceAccountUIDReservation(ctx, row.UID)
		if err != nil {
			return err
		}
		if !sameServiceAccountReservation(row, reservation) {
			if err := store.deleteIncompleteServiceAccountAuthoritative(ctx, row); err != nil {
				return err
			}
			return datastore.ErrAlreadyExists
		}
	}
	if err := store.insertServiceAccountListingProjection(ctx, row); err != nil {
		return err
	}
	if err := store.completeServiceAccountEnrollment(ctx, row); err != nil {
		return err
	}
	return nil
}

func (s *scyllaDatastore) insertServiceAccountAuthority(ctx context.Context, row *serviceAccountRow) (bool, error) {
	return s.insertAuthoritative(ctx, s.serviceAccountByNameTable, row)
}

func (s *scyllaDatastore) reserveServiceAccountUID(ctx context.Context, row *serviceAccountRow) (bool, error) {
	const stmt = "INSERT INTO service_accounts_by_cluster_uid (uid,name,creation_timestamp,enrollment_token) VALUES (?,?,?,?) IF NOT EXISTS"
	return s.session.Query(stmt, nil).WithContext(ctx).Bind(row.UID, row.Name, row.CreationTimestamp, row.EnrollmentToken).ExecCASRelease()
}

func (s *scyllaDatastore) completeServiceAccountEnrollment(ctx context.Context, row *serviceAccountRow) error {
	return finishServiceAccountEnrollment(ctx, s, row)
}

func finishServiceAccountEnrollment(ctx context.Context, store serviceAccountCompletionStore, row *serviceAccountRow) error {
	current, err := store.serviceAccountAuthority(ctx, row.Name)
	if err != nil {
		return err
	}
	if !sameServiceAccountEnrollmentIncarnation(current, row) ||
		(!current.EnrollmentComplete && !sameServiceAccountEnrollmentIdentity(current, row)) {
		return datastore.ErrConflict
	}
	reservation, err := store.serviceAccountUIDReservation(ctx, row.UID)
	if err != nil {
		return err
	}
	listing, err := store.serviceAccountListingProjection(ctx, row)
	if err != nil {
		return err
	}
	if !serviceAccountEnrollmentEvidenceMatches(current, reservation, listing) {
		return datastore.ErrConflict
	}
	fresh, err := store.serviceAccountAuthority(ctx, row.Name)
	if err != nil {
		return err
	}
	if !sameServiceAccountEnrollmentIdentity(current, fresh) || current.EnrollmentComplete != fresh.EnrollmentComplete {
		verified, verifyErr := verifiedCompletedServiceAccountEnrollment(ctx, store, row)
		if verifyErr == nil && verified != nil {
			row.ResourceVersion = verified.ResourceVersion
			return nil
		}
		return errors.Join(datastore.ErrConflict, verifyErr)
	}
	if current.EnrollmentComplete {
		row.ResourceVersion = current.ResourceVersion
		return nil
	}
	casErr := store.completeServiceAccountEnrollmentCAS(ctx, row)
	verified, verifyErr := verifiedCompletedServiceAccountEnrollment(ctx, store, row)
	if verifyErr == nil && verified != nil {
		row.ResourceVersion = verified.ResourceVersion
		return nil
	}
	if casErr != nil || verifyErr != nil {
		return fmt.Errorf("service account completion could not be verified after CAS: %w", errors.Join(casErr, verifyErr))
	}
	return fmt.Errorf("service account completion could not be verified after CAS: %w", datastore.ErrConflict)
}

func verifiedCompletedServiceAccountEnrollment(ctx context.Context, store serviceAccountCompletionStore, expected *serviceAccountRow) (*serviceAccountRow, error) {
	current, err := store.serviceAccountAuthority(ctx, expected.Name)
	if err != nil {
		return nil, err
	}
	if !sameServiceAccountEnrollmentIncarnation(current, expected) {
		return nil, datastore.ErrConflict
	}
	if !current.EnrollmentComplete {
		if !sameServiceAccountEnrollmentIdentity(current, expected) {
			return nil, datastore.ErrConflict
		}
		return nil, nil
	}
	reservation, err := store.serviceAccountUIDReservation(ctx, expected.UID)
	if err != nil {
		return nil, err
	}
	listing, err := store.serviceAccountListingProjection(ctx, current)
	if err != nil {
		return nil, err
	}
	if !serviceAccountEnrollmentEvidenceMatches(current, reservation, listing) {
		return nil, datastore.ErrConflict
	}
	fresh, err := store.serviceAccountAuthority(ctx, expected.Name)
	if err != nil {
		return nil, err
	}
	if !fresh.EnrollmentComplete || !sameServiceAccountEnrollmentIdentity(current, fresh) {
		return nil, datastore.ErrConflict
	}
	return fresh, nil
}

func (s *scyllaDatastore) completeServiceAccountEnrollmentCAS(ctx context.Context, row *serviceAccountRow) error {
	const stmt = "UPDATE service_accounts_by_cluster_name SET enrollment_complete=true WHERE name=? IF uid=? AND resource_version=? AND creation_timestamp=? AND enrollment_complete=false"
	applied, err := s.session.Query(stmt, nil).WithContext(ctx).Bind(row.Name, row.UID, row.ResourceVersion, row.CreationTimestamp).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func sameServiceAccountEnrollmentIdentity(left, right *serviceAccountRow) bool {
	return sameServiceAccountEnrollmentIncarnation(left, right) &&
		left.ResourceVersion != "" && left.ResourceVersion == right.ResourceVersion
}

func sameServiceAccountEnrollmentIncarnation(left, right *serviceAccountRow) bool {
	return left != nil && right != nil &&
		left.Name != "" && left.Name == right.Name &&
		left.UID != (gocql.UUID{}) && left.UID == right.UID &&
		left.EnrollmentToken == right.EnrollmentToken &&
		!left.CreationTimestamp.IsZero() && left.CreationTimestamp.Equal(right.CreationTimestamp) &&
		left.Generation == right.Generation &&
		left.DeletionTimestamp == nil && right.DeletionTimestamp == nil &&
		sameServiceAccountDeletionTimestamp(left.DeletionTimestamp, right.DeletionTimestamp)
}

func sameServiceAccountReservation(row *serviceAccountRow, reservation *serviceAccountIndexRow) bool {
	return row != nil && reservation != nil &&
		row.UID == reservation.UID && row.Name == reservation.Name &&
		row.CreationTimestamp.Equal(reservation.CreationTimestamp) &&
		row.EnrollmentToken == reservation.EnrollmentToken
}

func sameServiceAccountDeletionTimestamp(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func serviceAccountEnrollmentEvidenceMatches(authority *serviceAccountRow, reservation *serviceAccountIndexRow, listing *serviceAccountListingRow) bool {
	if authority == nil || reservation == nil || listing == nil ||
		authority.Name == "" || authority.UID == (gocql.UUID{}) ||
		authority.CreationTimestamp.IsZero() || authority.ResourceVersion == "" || authority.DeletionTimestamp != nil {
		return false
	}
	return sameServiceAccountReservation(authority, reservation) &&
		serviceAccountListingMatches(authority, listing)
}

func serviceAccountListingMatches(authority *serviceAccountRow, listing *serviceAccountListingRow) bool {
	return authority != nil && listing != nil &&
		listing.UID == authority.UID &&
		listing.Name == authority.Name &&
		listing.CreationTimestamp.Equal(authority.CreationTimestamp) &&
		listing.Bucket == namespaceBucket(authority.CreationTimestamp)
}

func (s *scyllaDatastore) serviceAccountUIDReservation(ctx context.Context, uid gocql.UUID) (*serviceAccountIndexRow, error) {
	stmt, names := s.serviceAccountByUIDTable.Get()
	var idx serviceAccountIndexRow
	if err := s.session.Query(stmt, names).WithContext(ctx).BindMap(qb.M{"uid": uid}).GetRelease(&idx); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, datastore.ErrNotFound
		}
		return nil, err
	}
	return &idx, nil
}

func (s *scyllaDatastore) serviceAccountAuthority(ctx context.Context, name string) (*serviceAccountRow, error) {
	stmt, names := s.serviceAccountByNameTable.Get()
	var row serviceAccountRow
	if err := s.session.Query(stmt, names).WithContext(ctx).BindMap(qb.M{"name": name}).GetRelease(&row); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, datastore.ErrNotFound
		}
		return nil, err
	}
	return &row, nil
}

func (s *scyllaDatastore) serviceAccountListingProjection(ctx context.Context, row *serviceAccountRow) (*serviceAccountListingRow, error) {
	const stmt = "SELECT bucket,creation_timestamp,uid,name FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?"
	var listing serviceAccountListingRow
	if err := s.session.Query(stmt, nil).WithContext(ctx).
		Bind(namespaceBucket(row.CreationTimestamp), row.CreationTimestamp, row.UID).GetRelease(&listing); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, datastore.ErrNotFound
		}
		return nil, err
	}
	return &listing, nil
}

func (s *scyllaDatastore) GetServiceAccountByUID(ctx context.Context, uid string) (*datastore.ServiceAccount, error) {
	parsed, err := gocql.ParseUUID(uid)
	if err != nil {
		return nil, datastore.ErrNotFound
	}
	idx, err := s.serviceAccountUIDReservation(ctx, parsed)
	if err != nil {
		return nil, err
	}
	row, err := s.serviceAccountAuthority(ctx, idx.Name)
	if err != nil {
		return nil, err
	}
	if !row.EnrollmentComplete || row.UID != parsed || !sameServiceAccountReservation(row, idx) {
		return nil, datastore.ErrNotFound
	}
	return fromServiceAccountRow(row)
}

func (s *scyllaDatastore) GetServiceAccountBySubject(ctx context.Context, name string) (*datastore.ServiceAccount, error) {
	row, err := s.serviceAccountAuthority(ctx, name)
	if err != nil {
		return nil, err
	}
	if !row.EnrollmentComplete {
		return nil, datastore.ErrNotFound
	}
	idx, err := s.serviceAccountUIDReservation(ctx, row.UID)
	if err != nil {
		return nil, err
	}
	if idx.Name != name || !sameServiceAccountReservation(row, idx) {
		return nil, datastore.ErrNotFound
	}
	return fromServiceAccountRow(row)
}

const maxServiceAccountAssertionReplayTTL = int64(2_147_483_647)

// TryConsumeServiceAccountAssertion conditionally writes the opaque JTI digest
// with a TTL ending at the assertion's replay-window expiry. Scylla LWT makes
// the first consume globally authoritative across API replicas.
func (s *scyllaDatastore) TryConsumeServiceAccountAssertion(ctx context.Context, jtiDigest string, expiresAt time.Time) (bool, error) {
	if jtiDigest == "" {
		return false, fmt.Errorf("%w: assertion JTI digest is required", datastore.ErrInvalidArgument)
	}
	ttl, err := serviceAccountAssertionReplayTTL(time.Now().UTC(), expiresAt)
	if err != nil {
		return false, err
	}
	const stmt = "INSERT INTO service_account_assertion_replays (jti_digest, consumed_at) VALUES (?, ?) IF NOT EXISTS USING TTL ?"
	applied, err := s.session.Query(stmt, nil).WithContext(ctx).Bind(jtiDigest, time.Now().UTC(), ttl).ExecCASRelease()
	if err != nil {
		return false, err
	}
	return applied, nil
}

func serviceAccountAssertionReplayTTL(now, expiresAt time.Time) (int, error) {
	remaining := expiresAt.Sub(now)
	if remaining <= 0 {
		return 0, fmt.Errorf("%w: assertion replay expiry must be in the future", datastore.ErrInvalidArgument)
	}
	seconds := int64(remaining / time.Second)
	if remaining%time.Second != 0 {
		seconds++
	}
	if seconds > maxServiceAccountAssertionReplayTTL {
		return 0, fmt.Errorf("%w: assertion replay expiry exceeds maximum TTL", datastore.ErrInvalidArgument)
	}
	return int(seconds), nil
}

func (s *scyllaDatastore) ListServiceAccounts(ctx context.Context, page datastore.PageParams) (*datastore.PageResult[datastore.ServiceAccount], error) {
	limit := page.Limit()
	backward := page.Last > 0
	items := make([]*datastore.ServiceAccount, 0, limit+1)
	lookups, queries := 0, 0
	for _, bucket := range serviceAccountBucketsForPage(page, time.Now().UTC()) {
		bucketPage := page
		if page.After != "" && !cursorInNamespaceBucket(page.After, bucket) {
			bucketPage.After = ""
		}
		if page.Before != "" && !cursorInNamespaceBucket(page.Before, bucket) {
			bucketPage.Before = ""
		}
		for {
			queries++
			if queries > 256 {
				return nil, fmt.Errorf("ServiceAccount listing exceeds query budget; repair stale projections")
			}
			pq := buildPaginatedSelect(s.serviceAccountByBucketTable, bucketPage, "bucket", bucket, serviceAccountClusterKeys, nil, nil)
			var rows []serviceAccountListingRow
			if err := s.session.Query(pq.Stmt, nil).WithContext(ctx).Bind(pq.Args...).SelectRelease(&rows); err != nil {
				return nil, err
			}
			for _, idx := range rows {
				lookups++
				if lookups > 4096 {
					return nil, fmt.Errorf("ServiceAccount listing exceeds lookup budget; repair stale projections")
				}
				if err := validateServiceAccountListingBucket(bucket, &idx); err != nil {
					return nil, err
				}
				row, err := resolveServiceAccountListing(ctx, s, &idx)
				if err != nil {
					if errors.Is(err, datastore.ErrNotFound) {
						continue
					}
					return nil, err
				}
				sa, err := fromServiceAccountRow(row)
				if err != nil {
					return nil, err
				}
				items = append(items, sa)
				if len(items) == limit+1 {
					break
				}
			}
			if len(items) == limit+1 || len(rows) < limit+1 {
				break
			}
			last := rows[len(rows)-1]
			cursor := encodeKeysetCursor(last.CreationTimestamp, last.UID.String())
			if backward {
				bucketPage.Before = cursor
			} else {
				bucketPage.After = cursor
			}
		}
		if len(items) == limit+1 {
			break
		}
	}
	if backward {
		reverseRows(items)
	}
	return buildPageResult(items, limit, page), nil
}

func validateServiceAccountListingBucket(bucket string, row *serviceAccountListingRow) error {
	if row.Bucket != bucket || row.Bucket != namespaceBucket(row.CreationTimestamp) {
		return fmt.Errorf("ServiceAccount listing has wrong bucket %q for uid %s created %s (expected %q); projection preserved",
			row.Bucket, row.UID, row.CreationTimestamp.UTC().Format(time.RFC3339Nano), namespaceBucket(row.CreationTimestamp))
	}
	return nil
}

func (s *scyllaDatastore) UpdateServiceAccountKeys(ctx context.Context, uid string, add []datastore.ServiceAccountPublicKey, removeKeyIDs []string, expectedResourceVersion string) (*datastore.ServiceAccount, error) {
	sa, err := s.GetServiceAccountByUID(ctx, uid)
	if err != nil {
		return nil, err
	}
	if err := datastore.ApplyServiceAccountKeyUpdate(sa, add, removeKeyIDs, expectedResourceVersion); err != nil {
		return nil, err
	}
	row, err := toServiceAccountRow(sa)
	if err != nil {
		return nil, err
	}
	if err := s.updateServiceAccountKeysAuthoritative(ctx, row, expectedResourceVersion); err != nil {
		return nil, err
	}
	return sa, nil
}

func (s *scyllaDatastore) SetServiceAccountDisabled(ctx context.Context, uid string, disabled bool) error {
	sa, err := s.GetServiceAccountByUID(ctx, uid)
	if err != nil {
		return err
	}
	if sa.CreationActor == datastore.LocalServiceAccountActor && sa.Disabled && !disabled {
		return fmt.Errorf("%w: disabled configured ServiceAccount cannot be re-enabled", datastore.ErrConflict)
	}
	expected := sa.ResourceVersion
	sa.Disabled = disabled
	datastore.AdvanceServiceAccountSystemVersion(sa)
	sa.UpdateTimestamp = time.Now().UTC()
	row, err := toServiceAccountRow(sa)
	if err != nil {
		return err
	}
	return s.updateServiceAccountDisabledAuthoritative(ctx, row, expected)
}

func (s *scyllaDatastore) DeleteServiceAccount(ctx context.Context, uid string) error {
	row, err := serviceAccountDeletionAuthority(ctx, s, uid)
	if err != nil {
		return err
	}
	if err := s.deleteServiceAccountAuthoritative(ctx, row, row.ResourceVersion); err != nil {
		return err
	}
	_ = s.deleteServiceAccountListingProjection(ctx, row)
	// UID reservations are permanent: they also record retired identities.
	return nil
}

func (s *scyllaDatastore) insertServiceAccountListingProjection(ctx context.Context, row *serviceAccountRow) error {
	_, err := s.insertMissingServiceAccountListingProjection(ctx, row)
	return err
}

func (s *scyllaDatastore) insertMissingServiceAccountListingProjection(ctx context.Context, row *serviceAccountRow) (bool, error) {
	applied, err := s.session.Query(
		"INSERT INTO service_accounts_by_cluster_bucket (bucket, creation_timestamp, uid, name) VALUES (?, ?, ?, ?) IF NOT EXISTS",
		nil,
	).WithContext(ctx).Bind(namespaceBucket(row.CreationTimestamp), row.CreationTimestamp, row.UID, row.Name).ExecCASRelease()
	if err != nil {
		return false, fmt.Errorf("scylla: insert service account listing projection: %w", err)
	}
	if applied {
		return true, nil
	}
	existing, err := s.serviceAccountListingProjection(ctx, row)
	if err != nil {
		return false, err
	}
	if !serviceAccountListingMatches(row, existing) {
		return false, datastore.ErrConflict
	}
	return false, nil
}

func (s *scyllaDatastore) deleteServiceAccountListingProjection(ctx context.Context, row *serviceAccountRow) error {
	_, err := s.session.Query(
		"DELETE FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=? IF name=?",
		nil,
	).WithContext(ctx).Bind(namespaceBucket(row.CreationTimestamp), row.CreationTimestamp, row.UID, row.Name).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: delete service account listing projection: %w", err)
	}
	return nil
}

func (s *scyllaDatastore) updateServiceAccountKeysAuthoritative(ctx context.Context, row *serviceAccountRow, expected string) error {
	const stmt = "UPDATE service_accounts_by_cluster_name SET generation=?,resource_version=?,update_timestamp=?,update_actor=?,public_keys=? " +
		"WHERE name=? IF uid=? AND resource_version=?"
	applied, err := s.session.Query(stmt, nil).WithContext(ctx).Bind(
		row.Generation, row.ResourceVersion, row.UpdateTimestamp, row.UpdateActor, row.PublicKeys,
		row.Name, row.UID, expected,
	).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) updateServiceAccountDisabledAuthoritative(ctx context.Context, row *serviceAccountRow, expected string) error {
	const stmt = "UPDATE service_accounts_by_cluster_name SET disabled=?,resource_version=?,update_timestamp=? " +
		"WHERE name=? IF uid=? AND resource_version=?"
	applied, err := s.session.Query(stmt, nil).WithContext(ctx).Bind(
		row.Disabled, row.ResourceVersion, row.UpdateTimestamp,
		row.Name, row.UID, expected,
	).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) deleteServiceAccountAuthoritative(ctx context.Context, row *serviceAccountRow, expected string) error {
	if row == nil || !row.EnrollmentComplete {
		return datastore.ErrConflict
	}
	const stmt = "DELETE FROM service_accounts_by_cluster_name WHERE name=? IF uid=? AND creation_timestamp=? AND resource_version=? AND enrollment_complete=true"
	return s.deleteAuthoritative(ctx, stmt, row.Name, row.UID, row.CreationTimestamp, expected)
}

func (s *scyllaDatastore) deleteIncompleteServiceAccountAuthoritative(ctx context.Context, row *serviceAccountRow) error {
	const stmt = "DELETE FROM service_accounts_by_cluster_name WHERE name=? IF uid=? AND resource_version=? AND creation_timestamp=? AND enrollment_token=? AND enrollment_complete=false"
	_, err := s.session.Query(stmt, nil).WithContext(ctx).
		Bind(row.Name, row.UID, row.ResourceVersion, row.CreationTimestamp, row.EnrollmentToken).ExecCASRelease()
	return err
}
