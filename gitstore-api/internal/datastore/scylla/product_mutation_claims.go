// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productClaim struct {
	Found             bool       `db:"-"`
	Generation        int64      `db:"generation"`
	OperationID       string     `db:"operation_id"`
	State             string     `db:"state"`
	NamespaceUID      gocql.UUID `db:"namespace_uid"`
	OwnerUID          gocql.UUID `db:"owner_uid"`
	Name              string     `db:"name"`
	CreationTimestamp time.Time  `db:"creation_timestamp"`
	LeaseEpoch        *int64     `db:"lease_epoch"`
	LeaseOwner        *string    `db:"lease_owner"`
}

type productMutationFenceKey struct{}

func productIntentContext(ctx context.Context, intent productMutationIntent) context.Context {
	return context.WithValue(ctx, productMutationFenceKey{}, intent)
}

func (s *scyllaDatastore) readProductClaims(ctx context.Context, row *productRow) (productClaim, productClaim, error) {
	var name, uid productClaim
	err := s.session.Query(
		"SELECT generation,operation_id,state,namespace_uid,owner_uid,creation_timestamp,lease_epoch,lease_owner FROM product_name_claims_by_key "+
			"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?", nil,
	).WithContext(ctx).Consistency(gocql.Serial).
		Bind(row.NamespaceUID, productNamespaceShard(row.Name), row.Name).GetRelease(&name)
	if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		return name, uid, err
	}
	name.Found = err == nil
	err = s.session.Query(
		"SELECT generation,operation_id,state,namespace_uid,name,creation_timestamp,lease_epoch,lease_owner FROM product_uid_claims_by_uid WHERE uid=?", nil,
	).WithContext(ctx).Consistency(gocql.Serial).Bind(row.UID).GetRelease(&uid)
	if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		return name, uid, err
	}
	uid.Found = err == nil
	return name, uid, nil
}

func nextProductClaimGeneration(claim productClaim, row *productRow, creating, name bool) (int64, error) {
	if !claim.Found {
		if creating {
			return 1, nil
		}
		return 0, datastore.ErrRepairRequired
	}
	if claim.Generation < 1 || claim.Generation == math.MaxInt64 || claim.OperationID == "" {
		return 0, datastore.ErrRepairRequired
	}
	if creating {
		if claim.State != "RELEASED" {
			return 0, datastore.ErrAlreadyExists
		}
	} else if claim.State != "LIVE" || claim.NamespaceUID != row.NamespaceUID ||
		!scyllaTimestampEqual(claim.CreationTimestamp, row.CreationTimestamp) ||
		(name && claim.OwnerUID != row.UID) || (!name && claim.Name != row.Name) {
		return 0, datastore.ErrConflict
	}
	return claim.Generation + 1, nil
}

func (s *scyllaDatastore) acquireProductIntentClaims(
	ctx context.Context, intent productMutationIntent, row *productRow, name, uid productClaim,
) error {
	if err := s.mutations.injector.Inject("acquire-product-name-claim", failureBefore); err != nil {
		return err
	}
	if err := s.acquireProductNameClaim(ctx, intent, row, name); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("acquire-product-uid-claim", failureBefore); err != nil {
		return err
	}
	return s.acquireProductUIDClaim(ctx, intent, row, uid)
}

func (s *scyllaDatastore) acquireProductNameClaim(
	ctx context.Context, intent productMutationIntent, row *productRow, name productClaim,
) error {
	if err := requireRetiredProductClaimPredecessor(ctx, s, name, row, true); err != nil {
		return err
	}
	nameStatement, nameArgs := productNameClaimAcquisition(intent, row, name)
	applied, err := s.session.Query(nameStatement, nil).WithContext(ctx).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(nameArgs...).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return s.productClaimCASConflict(ctx, intent, row, true)
	}
	return s.mutations.injector.Inject("acquire-product-name-claim", failureAfter)
}

func productNameClaimAcquisition(intent productMutationIntent, row *productRow, name productClaim) (string, []any) {
	nameStatement := "INSERT INTO product_name_claims_by_key " +
		"(namespace_uid,claim_shard,normalized_name,owner_uid,creation_timestamp,generation,operation_id,state) " +
		"VALUES (?,?,?,?,?,?,?,'CLAIMED') IF NOT EXISTS"
	nameArgs := []any{row.NamespaceUID, productNamespaceShard(row.Name), row.Name, row.UID,
		row.CreationTimestamp, intent.NameClaimGeneration, intent.OperationID}
	if name.Generation > 0 {
		nameStatement = "UPDATE product_name_claims_by_key SET owner_uid=?,creation_timestamp=?,generation=?,operation_id=?,state='CLAIMED',lease_epoch=null,lease_owner=null " +
			"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=? IF generation=? AND operation_id=? AND state=?"
		nameArgs = []any{row.UID, row.CreationTimestamp, intent.NameClaimGeneration, intent.OperationID,
			row.NamespaceUID, productNamespaceShard(row.Name), row.Name, name.Generation, name.OperationID, name.State}
		condition, values := productClaimLeasePredicate(name)
		nameStatement += condition
		nameArgs = append(nameArgs, values...)
	}
	return nameStatement, nameArgs
}

func (s *scyllaDatastore) acquireProductUIDClaim(
	ctx context.Context, intent productMutationIntent, row *productRow, uid productClaim,
) error {
	if err := requireRetiredProductClaimPredecessor(ctx, s, uid, row, false); err != nil {
		return err
	}
	uidStatement, uidArgs, err := productUIDClaimAcquisition(ctx, intent, row, uid)
	if err != nil {
		return err
	}
	applied, err := s.session.Query(uidStatement, nil).WithContext(ctx).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(uidArgs...).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return s.productClaimCASConflict(ctx, intent, row, false)
	}
	return s.mutations.injector.Inject("acquire-product-uid-claim", failureAfter)
}

func productUIDClaimAcquisition(ctx context.Context, intent productMutationIntent, row *productRow, uid productClaim) (string, []any, error) {
	uidStatement := "INSERT INTO product_uid_claims_by_uid " +
		"(uid,namespace_uid,name,creation_timestamp,generation,operation_id,state) VALUES (?,?,?,?,?,?,'CLAIMED') IF NOT EXISTS"
	uidArgs := []any{row.UID, row.NamespaceUID, row.Name, row.CreationTimestamp, intent.UIDClaimGeneration, intent.OperationID}
	var birthIdentity, birthVersion string
	if intent.Operation == "create" {
		payload, err := decodeProductIntentPayload(intent)
		if err != nil || payload.Next == nil || payload.Next.MutationOperationID != intent.OperationID {
			return "", nil, datastore.ErrRepairRequired
		}
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(payload.Next.TranslationSourceIdentity), &source) != nil ||
			source.NamespaceUID != intent.NamespaceUID.String() || source.MutationID != intent.OperationID ||
			source.WriteToken != "" || source.Canceled || source.Invalidated {
			return "", nil, datastore.ErrRepairRequired
		}
		if payload.BirthGrant != nil {
			if err := validateProductTranslationBirthGrantPayload(ctx, intent, payload); err != nil {
				return "", nil, err
			}
			source.WriteToken = payload.BirthGrant.Future.Token
		}
		raw, err := json.Marshal(source)
		if err != nil || len(raw) > 512 {
			return "", nil, datastore.ErrRepairRequired
		}
		birthIdentity, birthVersion = string(raw), payload.Next.ResourceVersion
		uidStatement = "INSERT INTO product_uid_claims_by_uid " +
			"(uid,namespace_uid,name,creation_timestamp,generation,operation_id,state,birth_projection_identity,birth_projection_version) " +
			"VALUES (?,?,?,?,?,?,'CLAIMED',?,?) IF NOT EXISTS"
		uidArgs = append(uidArgs, birthIdentity, birthVersion)
	}
	if uid.Generation > 0 {
		uidStatement = "UPDATE product_uid_claims_by_uid SET namespace_uid=?,name=?,creation_timestamp=?,generation=?,operation_id=?,state='CLAIMED',lease_epoch=null,lease_owner=null " +
			"WHERE uid=? IF generation=? AND operation_id=? AND state=?"
		uidArgs = []any{row.NamespaceUID, row.Name, row.CreationTimestamp, intent.UIDClaimGeneration, intent.OperationID,
			row.UID, uid.Generation, uid.OperationID, uid.State}
		if intent.Operation == "create" {
			uidStatement = "UPDATE product_uid_claims_by_uid SET namespace_uid=?,name=?,creation_timestamp=?,generation=?,operation_id=?,state='CLAIMED',lease_epoch=null,lease_owner=null," +
				"birth_projection_identity=?,birth_projection_version=? WHERE uid=? IF generation=? AND operation_id=? AND state=?"
			uidArgs = []any{row.NamespaceUID, row.Name, row.CreationTimestamp, intent.UIDClaimGeneration, intent.OperationID,
				birthIdentity, birthVersion, row.UID, uid.Generation, uid.OperationID, uid.State}
		}
		condition, values := productClaimLeasePredicate(uid)
		uidStatement += condition
		uidArgs = append(uidArgs, values...)
	}
	return uidStatement, uidArgs, nil
}

type productClaimIntentReader interface {
	readProductMutationIntentPage(context.Context, int8, string, int, ...bool) ([]productMutationIntent, error)
}

func requireRetiredProductClaimPredecessor(
	ctx context.Context, reader productClaimIntentReader, claim productClaim, row *productRow, name bool,
) error {
	if !claim.Found {
		return nil
	}
	if claim.Generation < 1 || claim.OperationID == "" {
		return datastore.ErrRepairRequired
	}
	uid := row.UID
	if name {
		uid = claim.OwnerUID
	}
	if uid == (gocql.UUID{}) {
		return datastore.ErrRepairRequired
	}
	// Intent publication precedes claim acquisition; removal follows both
	// terminal claim publications. Even COMPLETE must remain a blocker until
	// removal, so recovery never needs to lease a superseded generation.
	pending, err := reader.readProductMutationIntentPage(ctx, productNamespaceShard(uid.String()), claim.OperationID, 1, true)
	if err != nil {
		return err
	}
	if len(pending) != 0 {
		return datastore.ErrConflict
	}
	// The acquisition CAS still checks the frozen predecessor generation and
	// operation: another successor may have advanced it since this serial read.
	return nil
}

func productClaimLeasePredicate(claim productClaim) (string, []any) {
	condition := " AND lease_epoch=null"
	var values []any
	if claim.LeaseEpoch != nil {
		condition = " AND lease_epoch=?"
		values = append(values, *claim.LeaseEpoch)
	}
	if claim.LeaseOwner == nil {
		condition += " AND lease_owner=null"
	} else {
		condition += " AND lease_owner=?"
		values = append(values, *claim.LeaseOwner)
	}
	return condition, values
}

// Recovery completes any claim CAS interrupted after intent publication. The
// permanent generation prevents a delayed original CAS from reacquiring a
// predecessor after recovery has settled this intent.
func (s *scyllaDatastore) recoverProductIntentClaims(ctx context.Context, intent productMutationIntent, row *productRow) error {
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return err
	}
	for i := 0; i < 2; i++ {
		name, uid, err := s.readProductClaims(ctx, row)
		if err != nil {
			return err
		}
		claim, generation, before := name, intent.NameClaimGeneration, payload.NameClaimBefore
		if i == 1 {
			claim, generation, before = uid, intent.UIDClaimGeneration, payload.UIDClaimBefore
		}
		if i == 1 && !claim.Found && intent.Operation == "delete" && intent.Phase == "PREPARED" {
			if err := s.reconstitutePreparedDeleteUIDClaim(ctx, intent, payload, row, name); err != nil {
				return err
			}
			continue
		}
		if claim.Found && claim.Generation == generation && claim.OperationID == intent.OperationID {
			if claim.NamespaceUID != row.NamespaceUID || !scyllaTimestampEqual(claim.CreationTimestamp, row.CreationTimestamp) ||
				(i == 0 && claim.OwnerUID != row.UID) || (i == 1 && claim.Name != row.Name) ||
				(claim.State != "CLAIMED" && claim.State != "LIVE" && claim.State != "RELEASED") {
				return datastore.ErrRepairRequired
			}
			continue
		}
		if before == nil || !sameProductClaimSnapshot(claim, *before) {
			return datastore.ErrConflict
		}
		next, err := nextProductClaimGeneration(claim, row, intent.Operation == "create", i == 0)
		if err != nil || next != generation {
			return datastore.ErrConflict
		}
		if i == 0 {
			err = s.acquireProductNameClaim(ctx, intent, row, claim)
		} else {
			err = s.acquireProductUIDClaim(ctx, intent, row, claim)
		}
		if err != nil {
			// A racing original may have won the same CAS. A subsequent
			// recovery turn will verify its full identity before leasing it.
			return err
		}
	}
	return nil
}

func (s *scyllaDatastore) reconstitutePreparedDeleteUIDClaim(
	ctx context.Context, intent productMutationIntent, payload productMutationPayload, row *productRow, name productClaim,
) error {
	if intent.LeaseOwner == nil || *intent.LeaseOwner == "" || intent.LeaseEpoch < 1 ||
		intent.Phase != "PREPARED" || intent.Operation != "delete" ||
		validateRejectedProductMutation(ctx, intent, payload, row) != nil ||
		!name.Found || name.State != "CLAIMED" || name.Generation != intent.NameClaimGeneration ||
		name.OperationID != intent.OperationID || name.NamespaceUID != row.NamespaceUID ||
		name.OwnerUID != row.UID || !scyllaTimestampEqual(name.CreationTimestamp, row.CreationTimestamp) {
		return datastore.ErrConflict
	}
	next, err := nextProductClaimGeneration(*payload.UIDClaimBefore, row, false, false)
	if err != nil || next != intent.UIDClaimGeneration {
		return datastore.ErrConflict
	}
	store := scyllaProductRegistryRecoveryStore{store: s}
	decision, err := resolveProductRegistryMutation(ctx, store, intent, payload)
	if err != nil || decision.Committed {
		return errors.Join(datastore.ErrConflict, err)
	}
	key, err := productRegistryUIDKey(row.UID)
	if err != nil {
		return err
	}
	snapshot, err := readProductRegistrySnapshot(ctx, store, key)
	if err != nil || !productRegistryMutationImageClean(&snapshot.image) ||
		!productRegistryCreateProjectionMatches(&snapshot.image.productRow, payload.Previous, intent.OperationID) {
		return errors.Join(datastore.ErrConflict, err)
	}
	legacy, err := s.readProductLegacyProjection(ctx, payload.Previous)
	if err != nil || !productLegacyProjectionEqual(legacy, payload.Previous) {
		return errors.Join(datastore.ErrConflict, err)
	}
	nameKey := []any{row.NamespaceUID, productNamespaceShard(row.Name), row.Name}
	if err := applyProductClaimRecoveryFence(intent, name, intent.NameClaimGeneration,
		"product_name_claims_by_key", "namespace_uid=? AND claim_shard=? AND normalized_name=?",
		nameKey, true, func(statement string, values []any) (bool, error) {
			return s.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
				SerialConsistency(gocql.Serial).Bind(values...).ExecCASRelease()
		}); err != nil {
		return err
	}
	// The lease is installed in the same conditional insert as the claim.
	// A delayed original worker's null-lease claim CAS cannot match it.
	applied, err := s.session.Query(
		"INSERT INTO product_uid_claims_by_uid "+
			"(uid,namespace_uid,name,creation_timestamp,generation,operation_id,state,lease_epoch,lease_owner,"+
			"birth_projection_identity,birth_projection_version) VALUES (?,?,?,?,?,?,'CLAIMED',?,?,?,?) IF NOT EXISTS", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(
		row.UID, row.NamespaceUID, row.Name, row.CreationTimestamp, intent.UIDClaimGeneration,
		intent.OperationID, intent.LeaseEpoch, *intent.LeaseOwner,
		snapshot.uidClaim.BirthIdentity, snapshot.uidClaim.BirthVersion,
	).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func sameProductClaimSnapshot(a, b productClaim) bool {
	if a.Found != b.Found || a.Generation != b.Generation || a.OperationID != b.OperationID ||
		a.State != b.State || a.NamespaceUID != b.NamespaceUID || a.OwnerUID != b.OwnerUID ||
		a.Name != b.Name || !scyllaTimestampEqual(a.CreationTimestamp, b.CreationTimestamp) ||
		(a.LeaseEpoch == nil) != (b.LeaseEpoch == nil) || (a.LeaseOwner == nil) != (b.LeaseOwner == nil) {
		return false
	}
	return (a.LeaseEpoch == nil || *a.LeaseEpoch == *b.LeaseEpoch) &&
		(a.LeaseOwner == nil || *a.LeaseOwner == *b.LeaseOwner)
}

func (s *scyllaDatastore) productClaimCASConflict(ctx context.Context, intent productMutationIntent, row *productRow, nameClaim bool) error {
	if intent.Operation != "create" {
		return datastore.ErrConflict
	}
	name, uid, err := s.readProductClaims(ctx, row)
	if err != nil {
		return err
	}
	claim := uid
	if nameClaim {
		claim = name
	}
	if _, err := nextProductClaimGeneration(claim, row, true, nameClaim); err != nil {
		return err
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) cleanupPartialProductIntentClaims(ctx context.Context, intent productMutationIntent, row *productRow) error {
	return cleanupPartialProductIntentClaims(ctx, intent, row, func(statement string, args []any) (bool, error) {
		return s.session.Query(statement, nil).WithContext(ctx).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
	}, s.readProductClaims)
}

func cleanupPartialProductIntentClaims(
	ctx context.Context, intent productMutationIntent, row *productRow,
	executeCAS func(string, []any) (bool, error),
	readClaims func(context.Context, *productRow) (productClaim, productClaim, error),
) error {
	state := "LIVE"
	if intent.Operation == "create" {
		state = "RELEASED"
	}
	for i := 0; i < 2; i++ {
		statement := "UPDATE product_name_claims_by_key SET state=? WHERE namespace_uid=? AND claim_shard=? AND normalized_name=? " +
			"IF generation=? AND operation_id=? AND owner_uid=? AND creation_timestamp=? AND state='CLAIMED' AND lease_epoch=null AND lease_owner=null"
		args := []any{state, row.NamespaceUID, productNamespaceShard(row.Name), row.Name, intent.NameClaimGeneration,
			intent.OperationID, row.UID, row.CreationTimestamp}
		if i == 1 {
			statement = "UPDATE product_uid_claims_by_uid SET state=? WHERE uid=? " +
				"IF generation=? AND operation_id=? AND namespace_uid=? AND creation_timestamp=? AND state='CLAIMED' AND lease_epoch=null AND lease_owner=null"
			args = []any{state, row.UID, intent.UIDClaimGeneration, intent.OperationID, row.NamespaceUID, row.CreationTimestamp}
		}
		applied, err := executeCAS(statement, args)
		if err != nil {
			return err
		}
		if applied {
			continue
		}
		name, uid, err := readClaims(ctx, row)
		if err != nil {
			return err
		}
		claim, generation := name, intent.NameClaimGeneration
		if i == 1 {
			claim, generation = uid, intent.UIDClaimGeneration
		}
		if claim.Generation == generation && claim.OperationID == intent.OperationID {
			if claim.Found && claim.State == state && claim.NamespaceUID == row.NamespaceUID &&
				scyllaTimestampEqual(claim.CreationTimestamp, row.CreationTimestamp) &&
				(i == 0 && claim.OwnerUID == row.UID || i == 1 && claim.Name == row.Name) {
				continue
			}
			return datastore.ErrConflict
		}
	}
	return nil
}

func (s *scyllaDatastore) transitionProductIntentClaims(ctx context.Context, intent productMutationIntent, row *productRow, state string) error {
	name, uid, err := s.readProductClaims(ctx, row)
	if err != nil {
		return err
	}
	return applyProductIntentClaimTransitions(ctx, intent, row, state, [2]string{name.State, uid.State}, func(ctx context.Context, statement string, args []any) (bool, error) {
		return s.session.Query(statement, nil).WithContext(ctx).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
	})
}

func applyProductIntentClaimTransitions(
	ctx context.Context, intent productMutationIntent, row *productRow, state string, before [2]string,
	executeCAS func(context.Context, string, []any) (bool, error),
) error {
	if intent.NameClaimGeneration < 1 || intent.UIDClaimGeneration < 1 ||
		(state != "LIVE" && state != "RELEASED") {
		return datastore.ErrRepairRequired
	}
	for _, current := range before {
		if current != "CLAIMED" && current != "LIVE" && current != "RELEASED" {
			return datastore.ErrConflict
		}
		if current == "RELEASED" && state != "RELEASED" {
			return datastore.ErrConflict
		}
	}
	// Keep released rows: removing the generation would allow an old generation
	// to reacquire an absent row after a later owner has retired it.
	condition := " AND lease_epoch=null AND lease_owner=null"
	leaseArgs := []any{}
	if intent.LeaseOwner != nil {
		condition = " AND lease_epoch=? AND lease_owner=?"
		leaseArgs = []any{intent.LeaseEpoch, *intent.LeaseOwner}
	}
	nameArgs := []any{state, row.NamespaceUID, productNamespaceShard(row.Name), row.Name,
		intent.NameClaimGeneration, intent.OperationID, row.UID, row.CreationTimestamp, before[0]}
	nameArgs = append(nameArgs, leaseArgs...)
	applied, err := executeCAS(ctx,
		"UPDATE product_name_claims_by_key SET state=? WHERE namespace_uid=? AND claim_shard=? AND normalized_name=? "+
			"IF generation=? AND operation_id=? AND owner_uid=? AND creation_timestamp=? AND state=?"+condition,
		nameArgs,
	)
	if err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("%w: Product name claim changed generation", datastore.ErrConflict)
	}
	uidArgs := []any{state, row.UID, intent.UIDClaimGeneration, intent.OperationID, row.NamespaceUID, row.CreationTimestamp, before[1]}
	uidArgs = append(uidArgs, leaseArgs...)
	applied, err = executeCAS(ctx,
		"UPDATE product_uid_claims_by_uid SET state=? WHERE uid=? "+
			"IF generation=? AND operation_id=? AND namespace_uid=? AND creation_timestamp=? AND state=?"+condition,
		uidArgs,
	)
	if err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("%w: Product UID claim changed generation", datastore.ErrConflict)
	}
	return nil
}

func (s *scyllaDatastore) prepareProductClaimLeases(ctx context.Context, intent productMutationIntent, row *productRow, initial bool) error {
	name, uid, err := s.readProductClaims(ctx, row)
	if err != nil {
		return err
	}
	for i, claim := range []productClaim{name, uid} {
		generation := intent.NameClaimGeneration
		table, key := "product_name_claims_by_key", "namespace_uid=? AND claim_shard=? AND normalized_name=?"
		args := []any{row.NamespaceUID, productNamespaceShard(row.Name), row.Name}
		if i == 1 {
			generation, table, key, args = intent.UIDClaimGeneration, "product_uid_claims_by_uid", "uid=?", []any{row.UID}
		}
		if err := applyProductClaimRecoveryFence(intent, claim, generation, table, key, args, initial,
			func(statement string, values []any) (bool, error) {
				return s.session.Query(statement, nil).
					WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(values...).ExecCASRelease()
			}); err != nil {
			return err
		}
	}
	return nil
}

func applyProductClaimRecoveryFence(
	intent productMutationIntent, claim productClaim, generation int64, table, key string, args []any, initial bool,
	executeCAS func(string, []any) (bool, error),
) error {
	if intent.LeaseOwner == nil || *intent.LeaseOwner == "" || intent.LeaseEpoch < 1 ||
		claim.Generation != generation || claim.OperationID != intent.OperationID {
		return datastore.ErrConflict
	}
	if initial {
		if claim.LeaseEpoch != nil && *claim.LeaseEpoch == intent.LeaseEpoch &&
			claim.LeaseOwner != nil && *claim.LeaseOwner == *intent.LeaseOwner {
			initial = false
		} else if claim.LeaseEpoch != nil && *claim.LeaseEpoch >= intent.LeaseEpoch {
			return datastore.ErrConflict
		}
	}
	if initial {
		values := append([]any{intent.LeaseEpoch, *intent.LeaseOwner}, args...)
		values = append(values, generation, intent.OperationID)
		condition := " AND lease_epoch=null"
		if claim.LeaseEpoch != nil {
			condition = " AND lease_epoch=?"
			values = append(values, *claim.LeaseEpoch)
		}
		applied, err := executeCAS("UPDATE "+table+" SET lease_epoch=?,lease_owner=? WHERE "+key+
			" IF generation=? AND operation_id=?"+condition, values)
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
	}
	// Keep the owner durable; a later generation CAS, not expiry, fences it.
	values := append([]any{*intent.LeaseOwner}, args...)
	values = append(values, generation, intent.OperationID, intent.LeaseEpoch, *intent.LeaseOwner)
	applied, err := executeCAS("UPDATE "+table+" SET lease_owner=? WHERE "+key+
		" IF generation=? AND operation_id=? AND lease_epoch=? AND lease_owner=?", values)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}
