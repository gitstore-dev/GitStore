// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const categoryProductTargetsTable = "category_product_targets_by_product"
const categoryProductRetirementPage = 128
const categoryProductGuardRowKind = "GUARD"
const categoryProductLiveRowKind = "LIVE"

type categoryProductHead struct {
	ScopeToken           string    `db:"scope_token"`
	State                string    `db:"state"`
	RegistrationRevision string    `db:"registration_revision"`
	ClaimGeneration      int64     `db:"claim_generation"`
	CreationTimestamp    time.Time `db:"creation_timestamp"`
	Name                 string    `db:"name"`
	CursorCategory       string    `db:"cursor_category"`
	CursorLifetime       string    `db:"cursor_lifetime"`
	Categories           []string  `db:"categories"`
	ResourceVersion      string    `db:"resource_version"`
	OperationRevision    int64     `db:"operation_revision"`
	RecoveryEpoch        *string   `db:"recovery_epoch"`
}

type categoryProductTarget struct {
	CategoryUID       string    `db:"category_uid"`
	Lifetime          string    `db:"lifetime"`
	ScopeToken        string    `db:"scope_token"`
	CreationTimestamp time.Time `db:"creation_timestamp"`
	Shard             int8      `db:"shard"`
}

type categoryProductMaterial struct {
	Revision          string     `db:"revision"`
	ScopeToken        string     `db:"scope_token"`
	ResourceVersion   string     `db:"resource_version"`
	RecoveryEpoch     *string    `db:"recovery_epoch"`
	State             string     `db:"state"`
	NamespaceUID      gocql.UUID `db:"namespace_uid"`
	OperationRevision int64      `db:"operation_revision"`
}

type categoryProductOperationKey struct{}

type categoryProductOperation struct {
	NamespaceUID gocql.UUID
	ProductUID   gocql.UUID
	Head         categoryProductHead
}

func categoryProductNextOperation(head categoryProductHead, version string, categories []string, epoch string) (int64, error) {
	if head.OperationRevision < 0 || head.OperationRevision == math.MaxInt64 {
		return 0, datastore.ErrRepairRequired
	}
	same := head.ResourceVersion == version && len(head.Categories) == len(categories) &&
		categoryProductEpochValue(head.RecoveryEpoch) == epoch
	for _, category := range categories {
		same = same && slices.Contains(head.Categories, category)
	}
	if same && head.OperationRevision != 0 {
		return head.OperationRevision, nil
	}
	return head.OperationRevision + 1, nil
}

func categoryProductTransitionAllowed(current *categoryProductMaterial, operation int64, state, version, epoch string) error {
	if operation <= 0 {
		return datastore.ErrConflict
	}
	if current == nil {
		return nil
	}
	if current.OperationRevision > operation || compareResourceVersions(current.ResourceVersion, version) > 0 ||
		(current.OperationRevision == operation && categoryProductEpochValue(current.RecoveryEpoch) != epoch) ||
		(current.State == "RETIRED" && state != "RETIRED") {
		return datastore.ErrConflict
	}
	return nil
}

func categoryProductPinnedEpoch(operation categoryProductOperation, requested string) (string, error) {
	epoch := categoryProductEpochValue(operation.Head.RecoveryEpoch)
	if requested != "" && requested != epoch {
		return "", datastore.ErrConflict
	}
	return epoch, nil
}

func (s *scyllaDatastore) validateCategoryProductRecoveryEpoch(ctx context.Context, namespace, requested string) error {
	if requested == "" {
		return nil
	}
	current, err := s.categoryProductWriteEpoch(ctx, namespace)
	if err != nil {
		return err
	}
	if current != requested {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) categoryProductOperationContext(ctx context.Context, namespaceUID, uid gocql.UUID, token string) (context.Context, categoryProductOperation, error) {
	if operation, ok := ctx.Value(categoryProductOperationKey{}).(categoryProductOperation); ok {
		if operation.NamespaceUID != namespaceUID || operation.ProductUID != uid || operation.Head.ScopeToken != token {
			return ctx, operation, datastore.ErrConflict
		}
		return ctx, operation, nil
	}
	head, err := s.readCategoryProductHead(ctx, namespaceUID, uid)
	if err != nil {
		return ctx, categoryProductOperation{}, err
	}
	if head.ScopeToken != token || head.OperationRevision <= 0 {
		return ctx, categoryProductOperation{}, datastore.ErrConflict
	}
	operation := categoryProductOperation{NamespaceUID: namespaceUID, ProductUID: uid, Head: head}
	return context.WithValue(ctx, categoryProductOperationKey{}, operation), operation, nil
}

func categoryProductOperationAllows(operation categoryProductOperation, head categoryProductHead, category, state string) error {
	if operation.Head.ScopeToken != head.ScopeToken || operation.Head.OperationRevision != head.OperationRevision ||
		categoryProductEpochValue(operation.Head.RecoveryEpoch) != categoryProductEpochValue(head.RecoveryEpoch) ||
		head.OperationRevision <= 0 {
		return datastore.ErrConflict
	}
	switch state {
	case "ACTIVE":
		if head.State != "LIVE" || !slices.Contains(head.Categories, category) {
			return datastore.ErrConflict
		}
	case "ABSENT":
		if head.State != "LIVE" || slices.Contains(head.Categories, category) {
			return datastore.ErrConflict
		}
	case "RETIRED":
		if head.State != "CLOSING" && head.State != "CLOSED" {
			return datastore.ErrConflict
		}
	default:
		return datastore.ErrInvalidArgument
	}
	return nil
}

func (s *scyllaDatastore) authorizeCategoryProductOperation(ctx context.Context, operation categoryProductOperation, category, state string) error {
	head, err := s.readCategoryProductHead(ctx, operation.NamespaceUID, operation.ProductUID)
	if err != nil {
		return err
	}
	return categoryProductOperationAllows(operation, head, category, state)
}

func (s *scyllaDatastore) readCategoryProductHead(ctx context.Context, namespaceUID, uid gocql.UUID) (categoryProductHead, error) {
	var head categoryProductHead
	err := s.session.Query("SELECT scope_token,state,registration_revision,claim_generation,creation_timestamp,name,cursor_category,cursor_lifetime,categories,resource_version,operation_revision,recovery_epoch FROM "+
		categoryProductTargetsTable+" WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''", nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(namespaceUID, uid).GetRelease(&head)
	return head, err
}

func (s *scyllaDatastore) categoryProductClaim(ctx context.Context, product *datastore.Product, uid gocql.UUID) (productClaim, string, error) {
	var claim struct {
		productClaim
		BirthIdentity string `db:"birth_projection_identity"`
	}
	err := s.session.Query("SELECT namespace_uid,name,creation_timestamp,generation,operation_id,state,birth_projection_identity FROM product_uid_claims_by_uid WHERE uid=?", nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(uid).GetRelease(&claim)
	if errors.Is(err, gocql.ErrNotFound) {
		return productClaim{}, "", datastore.ErrProjectionNotReady
	}
	if err != nil {
		return productClaim{}, "", err
	}
	if claim.NamespaceUID == (gocql.UUID{}) || claim.Name != product.Name ||
		!scyllaTimestampEqual(claim.CreationTimestamp, product.CreationTimestamp) ||
		(product.NamespaceUID != "" && product.NamespaceUID != claim.NamespaceUID.String()) {
		return productClaim{}, "", datastore.ErrConflict
	}
	var birth translationTargetSourceRecord
	if json.Unmarshal([]byte(claim.BirthIdentity), &birth) != nil || birth.NamespaceUID != claim.NamespaceUID.String() {
		return productClaim{}, "", datastore.ErrRepairRequired
	}
	if token, err := gocql.ParseUUID(birth.MutationID); err != nil || token == (gocql.UUID{}) {
		return productClaim{}, "", datastore.ErrRepairRequired
	}
	return claim.productClaim, birth.MutationID, nil
}

func (s *scyllaDatastore) categoryProductSnapshot(ctx context.Context, product *datastore.Product, namespaceUID, uid gocql.UUID) error {
	if product.ProjectionSourceIdentity == "" {
		return datastore.ErrProjectionNotReady
	}
	var row productRow
	err := s.session.Query("SELECT * FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?", nil).
		WithContext(ctx).Consistency(gocql.Serial).
		Bind(namespaceUID, productNamespaceShard(product.UID), product.CreationTimestamp, uid).GetRelease(&row)
	if errors.Is(err, gocql.ErrNotFound) {
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	if row.Namespace != product.Namespace || row.Name != product.Name ||
		row.ResourceVersion != product.ResourceVersion || row.TranslationSourceIdentity != product.ProjectionSourceIdentity {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) ensureCategoryProductLifetime(ctx context.Context, product *datastore.Product, uid gocql.UUID) (productClaim, categoryProductHead, error) {
	claim, token, err := s.categoryProductClaim(ctx, product, uid)
	if err != nil {
		return claim, categoryProductHead{}, err
	}
	if intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent); ok && intent.ProductUID == uid {
		if intent.NamespaceUID != claim.NamespaceUID || intent.UIDClaimGeneration != claim.Generation ||
			intent.OperationID != claim.OperationID || (claim.State != "CLAIMED" && claim.State != "LIVE") {
			return claim, categoryProductHead{}, datastore.ErrConflict
		}
	} else if claim.State != "LIVE" {
		return claim, categoryProductHead{}, datastore.ErrProjectionNotReady
	}
	for range categoryProductWriteAttempts {
		head, readErr := s.readCategoryProductHead(ctx, claim.NamespaceUID, uid)
		if readErr != nil && !errors.Is(readErr, gocql.ErrNotFound) {
			return claim, head, readErr
		}
		// Read the head before validating the source: a stale caller must not
		// capture a replacement lifetime after its source check.
		if err := s.categoryProductSnapshot(ctx, product, claim.NamespaceUID, uid); err != nil {
			return claim, head, err
		}
		if readErr == nil && head.State == "LIVE" && head.ScopeToken == token &&
			head.Name == product.Name && scyllaTimestampEqual(head.CreationTimestamp, product.CreationTimestamp) {
			return claim, head, nil
		}
		revision, err := gocql.RandomUUID()
		if err != nil {
			return claim, head, err
		}
		if errors.Is(readErr, gocql.ErrNotFound) {
			_, err = s.session.Query("INSERT INTO "+categoryProductTargetsTable+
				" (namespace_uid,product_uid,category_uid,lifetime,scope_token,state,registration_revision,claim_generation,creation_timestamp,name,cursor_category,cursor_lifetime,categories,resource_version,operation_revision) "+
				"VALUES (?,?,'','',?,'LIVE',?,?,?,?,'','',?,?,1) IF NOT EXISTS", nil).
				WithContext(ctx).Bind(claim.NamespaceUID, uid, token, revision.String(), claim.Generation, product.CreationTimestamp, product.Name, []string{}, product.ResourceVersion).ExecCASRelease()
		} else if head.State == "CLOSED" && head.ScopeToken != token && claim.Generation > head.ClaimGeneration {
			_, err = s.session.Query("UPDATE "+categoryProductTargetsTable+
				" SET scope_token=?,state='LIVE',registration_revision=?,claim_generation=?,creation_timestamp=?,name=?,cursor_category='',cursor_lifetime='',categories=?,resource_version=?,operation_revision=1,recovery_epoch=null "+
				"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime='' IF state='CLOSED' AND scope_token=? AND claim_generation=?", nil).
				WithContext(ctx).Bind(token, revision.String(), claim.Generation, product.CreationTimestamp, product.Name, []string{}, product.ResourceVersion,
				claim.NamespaceUID, uid, head.ScopeToken, head.ClaimGeneration).ExecCASRelease()
		} else {
			return claim, head, datastore.ErrProjectionNotReady
		}
		if err != nil {
			return claim, head, err
		}
	}
	return claim, categoryProductHead{}, datastore.ErrConflict
}

func (s *scyllaDatastore) registerCategoryProductTarget(ctx context.Context, product *datastore.Product, uid gocql.UUID, categoryUID string, shard int8, epoch string) (productClaim, categoryProductHead, error) {
	for range categoryProductWriteAttempts {
		claim, head, err := s.ensureCategoryProductLifetime(ctx, product, uid)
		if err != nil {
			return claim, head, err
		}
		if operation, ok := ctx.Value(categoryProductOperationKey{}).(categoryProductOperation); ok {
			if operation.NamespaceUID != claim.NamespaceUID || operation.ProductUID != uid ||
				categoryProductOperationAllows(operation, head, categoryUID, "ACTIVE") != nil {
				return claim, head, datastore.ErrConflict
			}
			if _, err := categoryProductPinnedEpoch(operation, epoch); err != nil {
				return claim, head, err
			}
		} else if _, err := categoryProductPinnedEpoch(categoryProductOperation{Head: head}, epoch); err != nil {
			return claim, head, err
		}
		var target categoryProductTarget
		err = s.session.Query("SELECT category_uid,lifetime,scope_token,creation_timestamp,shard FROM "+categoryProductTargetsTable+
			" WHERE namespace_uid=? AND product_uid=? AND category_uid=? AND lifetime=?", nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(claim.NamespaceUID, uid, categoryUID, head.ScopeToken).GetRelease(&target)
		known := err == nil
		if known {
			if target.ScopeToken != head.ScopeToken || !scyllaTimestampEqual(target.CreationTimestamp, product.CreationTimestamp) || target.Shard != shard {
				return claim, head, datastore.ErrRepairRequired
			}
		}
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return claim, head, err
		}
		if compareResourceVersions(head.ResourceVersion, product.ResourceVersion) > 0 {
			return claim, head, datastore.ErrConflict
		}
		if head.ResourceVersion != product.ResourceVersion || !slices.Contains(head.Categories, categoryUID) {
			return claim, head, datastore.ErrConflict
		}
		categories := head.Categories
		revision, err := gocql.RandomUUID()
		if err != nil {
			return claim, head, err
		}
		batch := s.session.Session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.Cons = gocql.Quorum
		batch.SerialConsistency(gocql.Serial)
		batch.Query("UPDATE "+categoryProductTargetsTable+" SET registration_revision=?,categories=?,resource_version=? "+
			"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime='' "+
			"IF state='LIVE' AND scope_token=? AND registration_revision=? AND resource_version=? AND operation_revision=? AND recovery_epoch=?",
			revision.String(), categories, product.ResourceVersion, claim.NamespaceUID, uid, head.ScopeToken, head.RegistrationRevision, head.ResourceVersion, head.OperationRevision,
			categoryProductEpochArg(categoryProductEpochValue(head.RecoveryEpoch)))
		if !known {
			batch.Query("INSERT INTO "+categoryProductTargetsTable+
				" (namespace_uid,product_uid,category_uid,lifetime,scope_token,creation_timestamp,shard,state) "+
				"VALUES (?,?,?,?,?,?,?,'REGISTERED') IF NOT EXISTS",
				claim.NamespaceUID, uid, categoryUID, head.ScopeToken, head.ScopeToken, product.CreationTimestamp, shard)
		}
		applied, iter, err := s.session.Session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		if err != nil {
			return claim, head, err
		}
		if applied {
			head.RegistrationRevision = revision.String()
			head.Categories, head.ResourceVersion = categories, product.ResourceVersion
			return claim, head, nil
		}
	}
	return productClaim{}, categoryProductHead{}, datastore.ErrConflict
}

func (s *scyllaDatastore) upsertFencedCategoryProductMembership(ctx context.Context, product *datastore.Product, uid gocql.UUID, categoryUID string, shard int8, epoch string) error {
	claim, head, err := s.registerCategoryProductTarget(ctx, product, uid, categoryUID, shard, epoch)
	if err != nil {
		return err
	}
	if _, ok := ctx.Value(categoryProductOperationKey{}).(categoryProductOperation); !ok {
		ctx = context.WithValue(ctx, categoryProductOperationKey{}, categoryProductOperation{
			NamespaceUID: claim.NamespaceUID, ProductUID: uid, Head: head,
		})
	}
	ctx, operation, err := s.categoryProductOperationContext(ctx, claim.NamespaceUID, uid, head.ScopeToken)
	if err != nil {
		return err
	}
	epoch, err = categoryProductPinnedEpoch(operation, epoch)
	if err != nil {
		return err
	}
	for range categoryProductWriteAttempts {
		var current categoryProductMaterial
		err := s.session.Query("SELECT scope_token,state,resource_version,recovery_epoch,operation_revision FROM "+categoryProductsByProductTable+
			" WHERE namespace_uid=? AND product_uid=? AND scope_token=? AND category_uid=?", nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(claim.NamespaceUID, uid, head.ScopeToken, categoryUID).GetRelease(&current)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return err
		}
		if err == nil {
			if err := categoryProductTransitionAllowed(&current, operation.Head.OperationRevision, "ACTIVE", product.ResourceVersion, epoch); err != nil {
				return err
			}
		}
		if err == nil && current.ScopeToken == head.ScopeToken && current.ResourceVersion == product.ResourceVersion &&
			current.State == "ACTIVE" && current.OperationRevision == operation.Head.OperationRevision &&
			(epoch == "" || categoryProductEpochValue(current.RecoveryEpoch) == epoch) {
			return s.publishCategoryProductForward(ctx, product, uid, categoryUID, shard, epoch, claim.NamespaceUID, head.ScopeToken)
		}
		if err := s.authorizeCategoryProductOperation(ctx, operation, categoryUID, "ACTIVE"); err != nil {
			return err
		}
		var applied bool
		if errors.Is(err, gocql.ErrNotFound) {
			applied, err = s.session.Query("INSERT INTO "+categoryProductsByProductTable+
				" (namespace_uid,product_uid,category_uid,creation_timestamp,scope_token,shard,resource_version,recovery_epoch,state,operation_revision) VALUES (?,?,?,?,?,?,?,?,'ACTIVE',?) IF NOT EXISTS", nil).
				WithContext(ctx).Bind(claim.NamespaceUID, uid, categoryUID, product.CreationTimestamp, head.ScopeToken, shard, product.ResourceVersion, categoryProductEpochArg(epoch), operation.Head.OperationRevision).ExecCASRelease()
		} else {
			applied, err = s.session.Query("UPDATE "+categoryProductsByProductTable+
				" SET creation_timestamp=?,shard=?,resource_version=?,recovery_epoch=?,state='ACTIVE',operation_revision=? "+
				"WHERE namespace_uid=? AND product_uid=? AND scope_token=? AND category_uid=? IF state=? AND resource_version=? AND operation_revision=? AND recovery_epoch=?", nil).
				WithContext(ctx).Bind(product.CreationTimestamp, shard, product.ResourceVersion, categoryProductEpochArg(epoch), operation.Head.OperationRevision,
				claim.NamespaceUID, uid, head.ScopeToken, categoryUID, current.State, current.ResourceVersion, current.OperationRevision,
				categoryProductEpochArg(categoryProductEpochValue(current.RecoveryEpoch))).ExecCASRelease()
		}
		if err != nil {
			return err
		}
		if applied {
			return s.publishCategoryProductForward(ctx, product, uid, categoryUID, shard, epoch, claim.NamespaceUID, head.ScopeToken)
		}
	}
	return datastore.ErrConflict
}

// Only this helper mutates forward guards and their listing rows. Its conditional
// batch is confined to one table and partition, so retirement cannot race a
// separately acknowledged LIVE insertion.
func (s *scyllaDatastore) writeCategoryProductForward(ctx context.Context, product *datastore.Product, uid gocql.UUID, categoryUID string, shard int8, namespaceUID gocql.UUID, token, state, version, epoch string, current *categoryProductMaterial) (bool, error) {
	if state != "ACTIVE" && state != "ABSENT" && state != "RETIRED" {
		return false, datastore.ErrInvalidArgument
	}
	var operationRevision int64
	var authorizedOperation *categoryProductOperation
	_, hasOperation := ctx.Value(categoryProductOperationKey{}).(categoryProductOperation)
	if current != nil && current.State == state && state != "ACTIVE" && !hasOperation {
		// Replaying an exact terminal/nonmembership guard cannot change its intent.
		operationRevision = current.OperationRevision
	} else {
		var operation categoryProductOperation
		var err error
		ctx, operation, err = s.categoryProductOperationContext(ctx, namespaceUID, uid, token)
		if err != nil {
			return false, err
		}
		operationRevision = operation.Head.OperationRevision
		authorizedOperation = &operation
		if state == "ACTIVE" {
			epoch, err = categoryProductPinnedEpoch(operation, epoch)
			if err != nil {
				return false, err
			}
		} else {
			epoch = categoryProductEpochValue(operation.Head.RecoveryEpoch)
		}
	}
	if err := categoryProductTransitionAllowed(current, operationRevision, state, version, epoch); err != nil {
		return false, err
	}
	if current != nil {
		if current.NamespaceUID != namespaceUID || current.ScopeToken != token || current.Revision == "" {
			return false, datastore.ErrRepairRequired
		}
		if hasOperation && current.State == "RETIRED" && state == "RETIRED" {
			// Retirement and LIVE deletion were committed in the same batch.
			// A delayed retirement must not rewrite this terminal guard.
			if authorizedOperation.Head.State != "CLOSING" && authorizedOperation.Head.State != "CLOSED" {
				return false, datastore.ErrConflict
			}
			return true, nil
		}
	}
	if authorizedOperation != nil {
		if err := s.authorizeCategoryProductOperation(ctx, *authorizedOperation, categoryUID, state); err != nil {
			return false, err
		}
	}
	revision, err := gocql.RandomUUID()
	if err != nil {
		return false, err
	}
	batch := s.session.Session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.Cons = gocql.Quorum
	batch.SerialConsistency(gocql.Serial)
	if current == nil {
		batch.Query("INSERT INTO "+categoryProductsByCategoryTable+
			" (namespace,category_uid,shard,row_kind,creation_timestamp,product_uid,namespace_uid,scope_token,state,resource_version,recovery_epoch,revision,operation_revision) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?) IF NOT EXISTS",
			product.Namespace, categoryUID, shard, categoryProductGuardRowKind, product.CreationTimestamp, uid,
			namespaceUID, token, state, version, categoryProductEpochArg(epoch), revision.String(), operationRevision)
	} else {
		batch.Query("UPDATE "+categoryProductsByCategoryTable+
			" SET state=?,resource_version=?,recovery_epoch=?,revision=?,operation_revision=? "+
			"WHERE namespace=? AND category_uid=? AND shard=? AND row_kind=? AND creation_timestamp=? AND product_uid=? AND scope_token=? "+
			"IF namespace_uid=? AND state=? AND resource_version=? AND recovery_epoch=? AND revision=? AND operation_revision=?",
			state, version, categoryProductEpochArg(epoch), revision.String(), operationRevision,
			product.Namespace, categoryUID, shard, categoryProductGuardRowKind, product.CreationTimestamp, uid, token,
			namespaceUID, current.State, current.ResourceVersion, categoryProductEpochArg(categoryProductEpochValue(current.RecoveryEpoch)), current.Revision, current.OperationRevision)
	}
	if state == "ACTIVE" {
		// Establish the durable guard first. Every publication, including an
		// acknowledged retry, must subsequently CAS its exact ACTIVE guard.
		if current != nil && current.State == "ACTIVE" {
			batch.Query("INSERT INTO "+categoryProductsByCategoryTable+
				" (namespace,category_uid,shard,row_kind,creation_timestamp,product_uid,namespace_uid,scope_token,state,resource_version,recovery_epoch,revision,operation_revision) "+
				"VALUES (?,?,?,?,?,?,?,?,'ACTIVE',?,?,?,?)",
				product.Namespace, categoryUID, shard, categoryProductLiveRowKind, product.CreationTimestamp, uid,
				namespaceUID, token, version, categoryProductEpochArg(epoch), revision.String(), operationRevision)
		}
	} else {
		batch.Query("DELETE FROM "+categoryProductsByCategoryTable+
			" WHERE namespace=? AND category_uid=? AND shard=? AND row_kind=? AND creation_timestamp=? AND product_uid=? AND scope_token=?",
			product.Namespace, categoryUID, shard, categoryProductLiveRowKind, product.CreationTimestamp, uid, token)
	}
	applied, iter, err := s.session.Session.MapExecuteBatchCAS(batch, map[string]any{})
	if iter != nil {
		err = errors.Join(err, iter.Close())
	}
	return applied, err
}

func (s *scyllaDatastore) publishCategoryProductForward(ctx context.Context, product *datastore.Product, uid gocql.UUID, categoryUID string, shard int8, epoch string, namespaceUID gocql.UUID, token string) error {
	ctx, operation, err := s.categoryProductOperationContext(ctx, namespaceUID, uid, token)
	if err != nil {
		return err
	}
	epoch, err = categoryProductPinnedEpoch(operation, epoch)
	if err != nil {
		return err
	}
	for range categoryProductWriteAttempts {
		var current categoryProductMaterial
		err := s.session.Query("SELECT namespace_uid,scope_token,state,resource_version,recovery_epoch,revision,operation_revision FROM "+categoryProductsByCategoryTable+
			" WHERE namespace=? AND category_uid=? AND shard=? AND row_kind=? AND creation_timestamp=? AND product_uid=? AND scope_token=?", nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(product.Namespace, categoryUID, shard, categoryProductGuardRowKind, product.CreationTimestamp, uid, token).GetRelease(&current)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return err
		}
		if err == nil && current.ScopeToken == token {
			if current.NamespaceUID != namespaceUID || current.State == "RETIRED" {
				return datastore.ErrConflict
			}
			if err := categoryProductTransitionAllowed(&current, operation.Head.OperationRevision, "ACTIVE", product.ResourceVersion, epoch); err != nil {
				return err
			}
		} else if err == nil {
			return datastore.ErrProjectionNotReady
		}
		if err := s.mutations.injector.Inject("publish-category-product-forward", failureBefore); err != nil {
			return err
		}
		var expected *categoryProductMaterial
		if errors.Is(err, gocql.ErrNotFound) {
			expected = nil
		} else {
			expected = &current
		}
		applied, err := s.writeCategoryProductForward(ctx, product, uid, categoryUID, shard, namespaceUID, token, "ACTIVE", product.ResourceVersion, epoch, expected)
		if err != nil {
			return err
		}
		if applied && expected != nil && expected.State == "ACTIVE" {
			return s.mutations.injector.Inject("publish-category-product-forward", failureAfter)
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) removeCategoryProductForward(ctx context.Context, product *datastore.Product, uid gocql.UUID, categoryUID string, shard int8, namespaceUID gocql.UUID, token, state string) error {
	ctx, _, err := s.categoryProductOperationContext(ctx, namespaceUID, uid, token)
	if err != nil {
		return err
	}
	for range categoryProductWriteAttempts {
		var current categoryProductMaterial
		err := s.session.Query("SELECT namespace_uid,scope_token,state,resource_version,recovery_epoch,revision,operation_revision FROM "+categoryProductsByCategoryTable+
			" WHERE namespace=? AND category_uid=? AND shard=? AND row_kind=? AND creation_timestamp=? AND product_uid=? AND scope_token=?", nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(product.Namespace, categoryUID, shard, categoryProductGuardRowKind, product.CreationTimestamp, uid, token).GetRelease(&current)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return err
		}
		if err == nil {
			if current.ScopeToken != token || current.NamespaceUID != namespaceUID {
				return datastore.ErrConflict
			}
			if compareResourceVersions(current.ResourceVersion, product.ResourceVersion) > 0 {
				return datastore.ErrProjectionNotReady
			}
		}
		var expected *categoryProductMaterial
		version := product.ResourceVersion
		if err == nil {
			expected = &current
			if current.State == "RETIRED" {
				state, version = current.State, current.ResourceVersion
			}
		}
		applied, err := s.writeCategoryProductForward(ctx, product, uid, categoryUID, shard, namespaceUID, token, state, version, categoryProductEpochValue(current.RecoveryEpoch), expected)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrProjectionNotReady
}

func (s *scyllaDatastore) removeCategoryProductMaterial(ctx context.Context, product *datastore.Product, uid gocql.UUID, categoryUID string, namespaceUID gocql.UUID, token, state string) error {
	ctx, operation, err := s.categoryProductOperationContext(ctx, namespaceUID, uid, token)
	if err != nil {
		return err
	}
	for range categoryProductWriteAttempts {
		var current categoryProductMaterial
		err := s.session.Query("SELECT scope_token,state,resource_version,operation_revision,recovery_epoch FROM "+categoryProductsByProductTable+
			" WHERE namespace_uid=? AND product_uid=? AND scope_token=? AND category_uid=?", nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(namespaceUID, uid, token, categoryUID).GetRelease(&current)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return err
		}
		if err == nil {
			if err := categoryProductTransitionAllowed(&current, operation.Head.OperationRevision, state, product.ResourceVersion,
				categoryProductEpochValue(operation.Head.RecoveryEpoch)); err != nil {
				return err
			}
			if current.State == "RETIRED" || (current.State == state && current.ResourceVersion == product.ResourceVersion &&
				current.OperationRevision == operation.Head.OperationRevision) {
				return nil
			}
		}
		if err := s.authorizeCategoryProductOperation(ctx, operation, categoryUID, state); err != nil {
			return err
		}
		var applied bool
		if errors.Is(err, gocql.ErrNotFound) {
			applied, err = s.session.Query("INSERT INTO "+categoryProductsByProductTable+
				" (namespace_uid,product_uid,scope_token,category_uid,creation_timestamp,shard,resource_version,state,operation_revision,recovery_epoch) VALUES (?,?,?,?,?,?,?,?,?,?) IF NOT EXISTS", nil).
				WithContext(ctx).Bind(namespaceUID, uid, token, categoryUID, product.CreationTimestamp, categoryProductShard(product.UID), product.ResourceVersion, state, operation.Head.OperationRevision,
				categoryProductEpochArg(categoryProductEpochValue(operation.Head.RecoveryEpoch))).ExecCASRelease()
		} else {
			applied, err = s.session.Query("UPDATE "+categoryProductsByProductTable+
				" SET state=?,resource_version=?,operation_revision=?,recovery_epoch=? WHERE namespace_uid=? AND product_uid=? AND scope_token=? AND category_uid=? IF state=? AND resource_version=? AND operation_revision=? AND recovery_epoch=?", nil).
				WithContext(ctx).Bind(state, product.ResourceVersion, operation.Head.OperationRevision, categoryProductEpochArg(categoryProductEpochValue(operation.Head.RecoveryEpoch)),
				namespaceUID, uid, token, categoryUID, current.State, current.ResourceVersion, current.OperationRevision,
				categoryProductEpochArg(categoryProductEpochValue(current.RecoveryEpoch))).ExecCASRelease()
		}
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrProjectionNotReady
}

func (s *scyllaDatastore) deleteFencedCategoryProductMembership(ctx context.Context, product *datastore.Product, uid gocql.UUID, row categoryProductReverseRow) error {
	claim, head, err := s.ensureCategoryProductLifetime(ctx, product, uid)
	if err != nil {
		return err
	}
	if row.ScopeToken != "" && row.ScopeToken != head.ScopeToken {
		return nil
	}
	if compareResourceVersions(row.ResourceVersion, product.ResourceVersion) > 0 {
		return nil
	}
	if err := s.removeCategoryProductForward(ctx, product, uid, row.CategoryUID, row.Shard, claim.NamespaceUID, head.ScopeToken, "ABSENT"); err != nil {
		return err
	}
	return s.removeCategoryProductMaterial(ctx, product, uid, row.CategoryUID, claim.NamespaceUID, head.ScopeToken, "ABSENT")
}

func (s *scyllaDatastore) retireCategoryProductLifetime(ctx context.Context, product *datastore.Product, namespaceUID, uid gocql.UUID, generation int64) error {
	claim, token, err := s.categoryProductClaim(ctx, product, uid)
	if err != nil {
		return err
	}
	intent, owned := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !owned || intent.Operation != "delete" || intent.ProductUID != uid || intent.NamespaceUID != namespaceUID ||
		claim.NamespaceUID != namespaceUID || claim.Generation != generation || claim.OperationID != intent.OperationID ||
		(claim.State != "CLAIMED" && claim.State != "RELEASED") {
		return datastore.ErrConflict
	}
	var authorityUID gocql.UUID
	err = s.session.Session.Query("SELECT uid FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, productNamespaceShard(product.UID), product.CreationTimestamp, uid).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&authorityUID)
	if err == nil {
		return datastore.ErrProjectionNotReady
	}
	if !errors.Is(err, gocql.ErrNotFound) {
		return err
	}
	var head categoryProductHead
	for range categoryProductWriteAttempts {
		head, err = s.readCategoryProductHead(ctx, namespaceUID, uid)
		if err != nil && !errors.Is(err, gocql.ErrNotFound) {
			return err
		}
		if err == nil {
			if head.ScopeToken != token || head.Name != product.Name || !scyllaTimestampEqual(head.CreationTimestamp, product.CreationTimestamp) {
				return datastore.ErrConflict
			}
			if head.State == "CLOSED" && head.ClaimGeneration == generation {
				return nil
			}
			if head.State == "CLOSING" && head.ClaimGeneration == generation {
				break
			}
			if head.State != "LIVE" {
				return datastore.ErrProjectionNotReady
			}
		}
		var applied bool
		if errors.Is(err, gocql.ErrNotFound) {
			revision, randomErr := gocql.RandomUUID()
			if randomErr != nil {
				return randomErr
			}
			applied, err = s.session.Query("INSERT INTO "+categoryProductTargetsTable+
				" (namespace_uid,product_uid,category_uid,lifetime,scope_token,state,registration_revision,claim_generation,creation_timestamp,name,cursor_category,cursor_lifetime,operation_revision) "+
				"VALUES (?,?,'','',?,'CLOSING',?,?,?,?,'','',1) IF NOT EXISTS", nil).
				WithContext(ctx).Bind(namespaceUID, uid, token, revision.String(), generation, product.CreationTimestamp, product.Name).ExecCASRelease()
		} else {
			applied, err = s.session.Query("UPDATE "+categoryProductTargetsTable+
				" SET state='CLOSING',claim_generation=?,cursor_category='',cursor_lifetime='' "+
				"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime='' "+
				"IF state='LIVE' AND scope_token=? AND registration_revision=?", nil).
				WithContext(ctx).Bind(generation, namespaceUID, uid, token, head.RegistrationRevision).ExecCASRelease()
		}
		if err != nil {
			return err
		}
		if applied {
			head, err = s.readCategoryProductHead(ctx, namespaceUID, uid)
			if err != nil {
				return err
			}
			break
		}
	}
	if head.State != "CLOSING" || head.ScopeToken != token || head.ClaimGeneration != generation {
		return datastore.ErrProjectionNotReady
	}
	var targets []categoryProductTarget
	if err := s.session.Query("SELECT category_uid,lifetime,scope_token,creation_timestamp,shard FROM "+categoryProductTargetsTable+
		" WHERE namespace_uid=? AND product_uid=? AND (category_uid,lifetime)>(?,?) LIMIT ?", nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(namespaceUID, uid, head.CursorCategory, head.CursorLifetime, categoryProductRetirementPage).SelectRelease(&targets); err != nil {
		return err
	}
	for _, target := range targets {
		if target.Lifetime != target.ScopeToken {
			return datastore.ErrRepairRequired
		}
		if target.ScopeToken != token {
			continue
		}
		if !scyllaTimestampEqual(target.CreationTimestamp, product.CreationTimestamp) ||
			target.Shard != categoryProductShard(product.UID) || target.CategoryUID == "" {
			return datastore.ErrRepairRequired
		}
		if err := s.removeCategoryProductForward(ctx, product, uid, target.CategoryUID, target.Shard, namespaceUID, token, "RETIRED"); err != nil {
			return err
		}
		if err := s.removeCategoryProductMaterial(ctx, product, uid, target.CategoryUID, namespaceUID, token, "RETIRED"); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("retire-category-product-target", failureAfter); err != nil {
			return err
		}
	}
	if len(targets) != 0 {
		last := targets[len(targets)-1]
		applied, err := s.session.Query("UPDATE "+categoryProductTargetsTable+
			" SET cursor_category=?,cursor_lifetime=? WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime='' "+
			"IF state='CLOSING' AND scope_token=? AND claim_generation=? AND cursor_category=? AND cursor_lifetime=?", nil).
			WithContext(ctx).Bind(last.CategoryUID, last.Lifetime, namespaceUID, uid, token, generation, head.CursorCategory, head.CursorLifetime).ExecCASRelease()
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrProjectionNotReady
		}
		head.CursorCategory, head.CursorLifetime = last.CategoryUID, last.Lifetime
		if err := s.mutations.injector.Inject("retire-category-product-page", failureAfter); err != nil {
			return err
		}
	}
	if len(targets) == categoryProductRetirementPage {
		return datastore.ErrProjectionNotReady
	}
	applied, err := s.session.Query("UPDATE "+categoryProductTargetsTable+
		" SET state='CLOSED' WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime='' "+
		"IF state='CLOSING' AND scope_token=? AND claim_generation=? AND cursor_category=? AND cursor_lifetime=?", nil).
		WithContext(ctx).Bind(namespaceUID, uid, token, generation, head.CursorCategory, head.CursorLifetime).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) checkClosedCategoryProductLifetime(ctx context.Context, product *datastore.Product, uid gocql.UUID) error {
	claim, token, err := s.categoryProductClaim(ctx, product, uid)
	if err != nil {
		return err
	}
	if claim.State != "RELEASED" {
		return datastore.ErrProjectionNotReady
	}
	head, err := s.readCategoryProductHead(ctx, claim.NamespaceUID, uid)
	if errors.Is(err, gocql.ErrNotFound) {
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	if head.State != "CLOSED" || head.ScopeToken != token || head.ClaimGeneration != claim.Generation ||
		head.Name != product.Name || !scyllaTimestampEqual(head.CreationTimestamp, product.CreationTimestamp) {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

// LIVE heads use cursor_category for bounded pending removals; CLOSING heads
// use both cursor fields for retirement discovery instead.
func categoryProductPending(head categoryProductHead) ([]string, error) {
	if head.CursorCategory == "" {
		return nil, nil
	}
	var pending []string
	if json.Unmarshal([]byte(head.CursorCategory), &pending) != nil || len(pending) == 0 || len(pending) > categoryProductRetirementPage {
		return nil, datastore.ErrRepairRequired
	}
	for i, category := range pending {
		if category == "" || slices.Contains(pending[:i], category) {
			return nil, datastore.ErrRepairRequired
		}
	}
	return pending, nil
}

func categoryProductPendingJSON(pending []string) string {
	if len(pending) == 0 {
		return ""
	}
	encoded, _ := json.Marshal(pending)
	return string(encoded)
}

func categoryProductNextPending(head categoryProductHead, wanted map[string]struct{}) ([]string, error) {
	pending, err := categoryProductPending(head)
	if err != nil {
		return nil, err
	}
	next := make([]string, 0, len(head.Categories))
	for _, category := range append(pending, head.Categories...) {
		if _, keep := wanted[category]; !keep && !slices.Contains(next, category) {
			next = append(next, category)
		}
	}
	if len(next) > categoryProductRetirementPage {
		return nil, datastore.ErrProjectionNotReady
	}
	return next, nil
}

// Each removal is authorized by the exact head revision and uses the guard
// snapshot taken before that authorization. A delayed cleanup cannot remove a
// subsequently published guard, even when both writers use the same version.
func (s *scyllaDatastore) cleanupCategoryProductPending(ctx context.Context, product *datastore.Product, uid, namespaceUID gocql.UUID, token string, retain map[string]struct{}, expectedRevision *string) error {
	ctx, operation, err := s.categoryProductOperationContext(ctx, namespaceUID, uid, token)
	if err != nil {
		return err
	}
	for range categoryProductRetirementPage + 1 {
		head, err := s.readCategoryProductHead(ctx, namespaceUID, uid)
		if err != nil {
			return err
		}
		if head.State != "LIVE" || head.ScopeToken != token || head.OperationRevision != operation.Head.OperationRevision ||
			categoryProductEpochValue(head.RecoveryEpoch) != categoryProductEpochValue(operation.Head.RecoveryEpoch) ||
			compareResourceVersions(head.ResourceVersion, product.ResourceVersion) > 0 {
			return datastore.ErrConflict
		}
		if head.RegistrationRevision == "" || (*expectedRevision != "" && head.RegistrationRevision != *expectedRevision) {
			return datastore.ErrConflict
		}
		*expectedRevision = head.RegistrationRevision
		pending, err := categoryProductPending(head)
		if err != nil {
			return err
		}
		index := -1
		for i, category := range pending {
			if _, keep := retain[category]; !keep {
				index = i
				break
			}
		}
		if index < 0 {
			return nil
		}
		category := pending[index]
		if slices.Contains(head.Categories, category) {
			return datastore.ErrRepairRequired
		}
		shard := categoryProductShard(product.UID)
		var target categoryProductTarget
		targetErr := s.session.Query("SELECT category_uid,lifetime,scope_token,creation_timestamp,shard FROM "+categoryProductTargetsTable+
			" WHERE namespace_uid=? AND product_uid=? AND category_uid=? AND lifetime=?", nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(namespaceUID, uid, category, token).GetRelease(&target)
		if targetErr != nil && !errors.Is(targetErr, gocql.ErrNotFound) {
			return targetErr
		}
		if targetErr == nil && (target.ScopeToken != token || target.Lifetime != token ||
			!scyllaTimestampEqual(target.CreationTimestamp, product.CreationTimestamp) || target.Shard != shard) {
			return datastore.ErrRepairRequired
		}
		var guard categoryProductMaterial
		guardErr := s.session.Query("SELECT namespace_uid,scope_token,state,resource_version,recovery_epoch,revision,operation_revision FROM "+categoryProductsByCategoryTable+
			" WHERE namespace=? AND category_uid=? AND shard=? AND row_kind=? AND creation_timestamp=? AND product_uid=? AND scope_token=?", nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(product.Namespace, category, shard, categoryProductGuardRowKind, product.CreationTimestamp, uid, token).GetRelease(&guard)
		if guardErr != nil && !errors.Is(guardErr, gocql.ErrNotFound) {
			return guardErr
		}
		var material categoryProductMaterial
		materialErr := s.session.Query("SELECT scope_token,state,resource_version,operation_revision FROM "+categoryProductsByProductTable+
			" WHERE namespace_uid=? AND product_uid=? AND scope_token=? AND category_uid=?", nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(namespaceUID, uid, token, category).GetRelease(&material)
		if materialErr != nil && !errors.Is(materialErr, gocql.ErrNotFound) {
			return materialErr
		}
		if guardErr == nil && (guard.State != "ACTIVE" && guard.State != "ABSENT" && guard.State != "RETIRED" || guard.ResourceVersion == "") {
			return datastore.ErrRepairRequired
		}
		if materialErr == nil && (material.ScopeToken != token || material.ResourceVersion == "" ||
			(material.State != "ACTIVE" && material.State != "ABSENT" && material.State != "RETIRED")) {
			return datastore.ErrRepairRequired
		}
		if (guardErr == nil && compareResourceVersions(guard.ResourceVersion, product.ResourceVersion) > 0) ||
			(materialErr == nil && compareResourceVersions(material.ResourceVersion, product.ResourceVersion) > 0) {
			return datastore.ErrConflict
		}
		if err := s.categoryProductSnapshot(ctx, product, namespaceUID, uid); err != nil {
			return err
		}
		revision, err := gocql.RandomUUID()
		if err != nil {
			return err
		}
		batch := s.session.Session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.Cons = gocql.Quorum
		batch.SerialConsistency(gocql.Serial)
		batch.Query("UPDATE "+categoryProductTargetsTable+
			" SET registration_revision=? WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime='' "+
			"IF state='LIVE' AND scope_token=? AND registration_revision=? AND resource_version=? AND cursor_category=? AND operation_revision=? AND recovery_epoch=?",
			revision.String(), namespaceUID, uid, token, head.RegistrationRevision, head.ResourceVersion, head.CursorCategory, operation.Head.OperationRevision,
			categoryProductEpochArg(categoryProductEpochValue(operation.Head.RecoveryEpoch)))
		if errors.Is(targetErr, gocql.ErrNotFound) {
			batch.Query("INSERT INTO "+categoryProductTargetsTable+
				" (namespace_uid,product_uid,category_uid,lifetime,scope_token,creation_timestamp,shard,state) "+
				"VALUES (?,?,?,?,?,?,?,'REGISTERED') IF NOT EXISTS",
				namespaceUID, uid, category, token, token, product.CreationTimestamp, shard)
		}
		applied, iter, err := s.session.Session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		var expected *categoryProductMaterial
		state, version := "ABSENT", product.ResourceVersion
		if guardErr == nil {
			expected = &guard
			if guard.State == "RETIRED" {
				state, version = guard.State, guard.ResourceVersion
			}
		}
		applied, err = s.writeCategoryProductForward(ctx, product, uid, category, shard, namespaceUID, token,
			state, version, categoryProductEpochValue(guard.RecoveryEpoch), expected)
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		if err := s.mutations.injector.Inject("remove-pending-category-product-forward", failureAfter); err != nil {
			return err
		}
		materialState := "ABSENT"
		if materialErr == nil && material.State == "RETIRED" {
			// A terminal lifetime is already absent and must never be reopened.
			materialState = "RETIRED"
		}
		if materialState != "RETIRED" {
			if err := s.removeCategoryProductMaterial(ctx, product, uid, category, namespaceUID, token, materialState); err != nil {
				return err
			}
		}
		pending = slices.Delete(pending, index, index+1)
		applied, err = s.session.Query("UPDATE "+categoryProductTargetsTable+
			" SET cursor_category=? WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime='' "+
			"IF state='LIVE' AND scope_token=? AND registration_revision=? AND resource_version=? AND cursor_category=? AND operation_revision=? AND recovery_epoch=?", nil).
			WithContext(ctx).Bind(categoryProductPendingJSON(pending), namespaceUID, uid, token, revision.String(), head.ResourceVersion, head.CursorCategory, operation.Head.OperationRevision,
			categoryProductEpochArg(categoryProductEpochValue(operation.Head.RecoveryEpoch))).ExecCASRelease()
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		*expectedRevision = revision.String()
	}
	return datastore.ErrProjectionNotReady
}

func (s *scyllaDatastore) replaceFencedCategoryProductMembership(ctx context.Context, product *datastore.Product, categories []string, epoch string) error {
	uid, err := gocql.ParseUUID(product.UID)
	if err != nil {
		return fmt.Errorf("%w: invalid Product UID", datastore.ErrInvalidArgument)
	}
	if err := s.validateCategoryProductRecoveryEpoch(ctx, product.Namespace, epoch); err != nil {
		return err
	}
	claim, head, err := s.ensureCategoryProductLifetime(ctx, product, uid)
	if err != nil {
		return err
	}
	if err := s.validateCategoryProductRecoveryEpoch(ctx, product.Namespace, epoch); err != nil {
		return err
	}
	if len(head.Categories) > categoryProductRetirementPage || len(categories) > categoryProductRetirementPage ||
		compareResourceVersions(head.ResourceVersion, product.ResourceVersion) > 0 {
		return datastore.ErrProjectionNotReady
	}
	seen := make(map[string]struct{}, len(categories))
	wanted := make([]string, 0, len(categories))
	for _, categoryUID := range categories {
		if categoryUID == "" {
			continue
		}
		if _, ok := seen[categoryUID]; ok {
			continue
		}
		seen[categoryUID] = struct{}{}
		wanted = append(wanted, categoryUID)
	}
	// Finish earlier removals first, except for targets the current source
	// wants again. This bounds the next durable pending set to the old head.
	expectedRevision := head.RegistrationRevision
	if err := s.cleanupCategoryProductPending(ctx, product, uid, claim.NamespaceUID, head.ScopeToken, seen, &expectedRevision); err != nil {
		return err
	}
	claim, head, err = s.ensureCategoryProductLifetime(ctx, product, uid)
	if err != nil {
		return err
	}
	if head.RegistrationRevision != expectedRevision || compareResourceVersions(head.ResourceVersion, product.ResourceVersion) > 0 || len(head.Categories) > categoryProductRetirementPage {
		return datastore.ErrConflict
	}
	nextPending, err := categoryProductNextPending(head, seen)
	if err != nil {
		return err
	}
	if err := s.validateCategoryProductRecoveryEpoch(ctx, product.Namespace, epoch); err != nil {
		return err
	}
	if epoch == "" {
		epoch = categoryProductEpochValue(head.RecoveryEpoch)
	}
	operationRevision, err := categoryProductNextOperation(head, product.ResourceVersion, wanted, epoch)
	if err != nil {
		return err
	}
	revision, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	applied, err := s.session.Query("UPDATE "+categoryProductTargetsTable+
		" SET categories=?,resource_version=?,registration_revision=?,cursor_category=?,operation_revision=?,recovery_epoch=? WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime='' "+
		"IF state='LIVE' AND scope_token=? AND registration_revision=? AND resource_version=? AND cursor_category=? AND operation_revision=? AND recovery_epoch=?", nil).
		WithContext(ctx).Bind(wanted, product.ResourceVersion, revision.String(), categoryProductPendingJSON(nextPending), operationRevision, categoryProductEpochArg(epoch), claim.NamespaceUID, uid,
		head.ScopeToken, head.RegistrationRevision, head.ResourceVersion, head.CursorCategory, head.OperationRevision, categoryProductEpochArg(categoryProductEpochValue(head.RecoveryEpoch))).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	head.Categories, head.ResourceVersion, head.OperationRevision = wanted, product.ResourceVersion, operationRevision
	head.RecoveryEpoch = nil
	if epoch != "" {
		head.RecoveryEpoch = &epoch
	}
	ctx = context.WithValue(ctx, categoryProductOperationKey{}, categoryProductOperation{NamespaceUID: claim.NamespaceUID, ProductUID: uid, Head: head})
	if err := s.mutations.injector.Inject("publish-category-product-head", failureAfter); err != nil {
		return err
	}
	for _, categoryUID := range wanted {
		if err := s.upsertFencedCategoryProductMembership(ctx, product, uid, categoryUID, categoryProductShard(product.UID), epoch); err != nil {
			return err
		}
	}
	if err := s.mutations.injector.Inject("cleanup-category-product-pending", failureBefore); err != nil {
		return err
	}
	expectedRevision = ""
	if err := s.cleanupCategoryProductPending(ctx, product, uid, claim.NamespaceUID, head.ScopeToken, nil, &expectedRevision); err != nil {
		return err
	}
	current, err := s.readCategoryProductHead(ctx, claim.NamespaceUID, uid)
	if err != nil {
		return err
	}
	if current.State != "LIVE" || current.ScopeToken != head.ScopeToken || current.ResourceVersion != product.ResourceVersion ||
		current.RegistrationRevision != expectedRevision || current.OperationRevision != operationRevision ||
		categoryProductEpochValue(current.RecoveryEpoch) != epoch ||
		current.CursorCategory != "" || len(current.Categories) != len(wanted) {
		return datastore.ErrConflict
	}
	for _, category := range wanted {
		if !slices.Contains(current.Categories, category) {
			return datastore.ErrConflict
		}
	}
	return s.fenceCategoryProductMembership(ctx, product, uid, seen)
}

func (s *scyllaDatastore) replaceFencedCategoryProducts(ctx context.Context, product *datastore.Product, categories []string) error {
	if product == nil {
		return fmt.Errorf("%w: product is nil", datastore.ErrInvalidArgument)
	}
	uid, err := gocql.ParseUUID(product.UID)
	if err != nil {
		return datastore.ErrInvalidArgument
	}
	if intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent); ok && intent.ProductUID == uid && intent.Operation == "delete" && len(categories) == 0 {
		return s.retireCategoryProductLifetime(ctx, product, intent.NamespaceUID, uid, intent.UIDClaimGeneration)
	}
	claim, _, err := s.categoryProductClaim(ctx, product, uid)
	if err != nil {
		return err
	}
	if claim.State == "RELEASED" {
		return s.checkClosedCategoryProductLifetime(ctx, product, uid)
	}
	epoch, err := s.categoryProductWriteEpoch(ctx, product.Namespace)
	if err != nil {
		return err
	}
	return s.replaceFencedCategoryProductMembership(ctx, product, categories, epoch)
}
