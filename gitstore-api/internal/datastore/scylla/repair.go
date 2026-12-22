// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

func (s *scyllaDatastore) RepairRBACProjection(ctx context.Context, tier string, revision uint64) error {
	if !rbac.ValidTier(tier) {
		return datastore.RBACError(rbac.ErrInvalid)
	}
	return repairRBACProjection(ctx, tier, revision, s.readRBACTier, func(ctx context.Context, step rbacRepairStep) error {
		var err error
		if step.Removed {
			err = s.retireRBACProjectionRow(ctx, tier, rbacEntry(step.Key),
				"INSERT INTO rbac_resources_by_id (uid,deleted) VALUES (?,true) IF NOT EXISTS", []any{step.UID},
				"UPDATE rbac_resources_by_id SET deleted=true,tier=null,entry=null WHERE uid=? IF tier=? AND entry=? AND deleted=false",
				[]any{step.UID, tier, rbacEntry(step.Key)},
				"SELECT tier,entry,deleted FROM rbac_resources_by_id WHERE uid=?", step.UID)
		} else {
			entry := rbacEntry(step.Key)
			err = s.ensureRBACProjectionRow(ctx, tier, entry,
				"INSERT INTO rbac_resources_by_id (uid,tier,entry,deleted) VALUES (?,?,?,false) IF NOT EXISTS",
				[]any{step.UID, tier, entry},
				"SELECT tier,entry,deleted FROM rbac_resources_by_id WHERE uid=?", step.UID)
		}
		if err != nil {
			return err
		}
		if step.Removed && step.BeforeRoleUID != "" {
			err = s.retireRBACProjectionRow(ctx, tier, rbacEntry(step.Key),
				"INSERT INTO rbac_bindings_by_role (role_uid,binding_uid,deleted) VALUES (?,?,true) IF NOT EXISTS",
				[]any{step.BeforeRoleUID, step.UID},
				"UPDATE rbac_bindings_by_role SET deleted=true,tier=null,entry=null WHERE role_uid=? AND binding_uid=? IF tier=? AND entry=? AND deleted=false",
				[]any{step.BeforeRoleUID, step.UID, tier, rbacEntry(step.Key)},
				"SELECT tier,entry,deleted FROM rbac_bindings_by_role WHERE role_uid=? AND binding_uid=?", step.BeforeRoleUID, step.UID)
		} else if step.AfterRoleUID != "" {
			entry := rbacEntry(step.Key)
			err = s.ensureRBACProjectionRow(ctx, tier, entry,
				"INSERT INTO rbac_bindings_by_role (role_uid,binding_uid,tier,entry,deleted) VALUES (?,?,?,?,false) IF NOT EXISTS",
				[]any{step.AfterRoleUID, step.UID, tier, entry},
				"SELECT tier,entry,deleted FROM rbac_bindings_by_role WHERE role_uid=? AND binding_uid=?", step.AfterRoleUID, step.UID)
		}
		if err != nil {
			return err
		}
		return nil
	}, func(ctx context.Context, tier string, revision uint64) (bool, error) {
		return s.session.Session.Query("UPDATE rbac_resources_by_scope SET repair=? WHERE tier=? AND entry=? IF revision=?",
			[]byte("[]"), tier, "", revision).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	})
}

func repairRBACProjection(ctx context.Context, tier string, revision uint64,
	read func(context.Context, string) (rbac.TierState, []rbacRepairStep, error),
	apply func(context.Context, rbacRepairStep) error,
	clear func(context.Context, string, uint64) (bool, error),
) error {
	state, steps, err := read(ctx, tier)
	if err != nil {
		return err
	}
	if state.Revision != revision {
		return datastore.RBACError(rbac.ErrConflict)
	}
	if err := runRBACSteps(ctx, steps, apply); err != nil {
		return err
	}
	if len(steps) == 0 {
		// Pending is defined by a nonempty decoded repair list.
		return nil
	}
	return finishRBACRepair(ctx, tier, revision, clear)
}

func (s *scyllaDatastore) retireRBACProjectionRow(ctx context.Context, tier, entry, insert string, values []any, update string, updateValues []any, read string, key ...any) error {
	applied, err := s.session.Session.Query(insert, values...).WithContext(ctx).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil || applied {
		return err
	}
	applied, err = s.session.Session.Query(update, updateValues...).WithContext(ctx).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil || applied {
		return err
	}
	var currentTier, currentEntry *string
	var deleted *bool
	err = s.session.Session.Query(read, key...).WithContext(ctx).Consistency(gocql.Serial).
		Scan(&currentTier, &currentEntry, &deleted)
	if err != nil {
		return err
	}
	if deleted != nil && *deleted {
		return nil
	}
	return fmt.Errorf("scylla: RBAC projection cannot be retired for %s/%s: %w", tier, entry, datastore.RBACError(rbac.ErrConflict))
}

func (s *scyllaDatastore) ensureRBACProjectionRow(ctx context.Context, tier, entry, insert string, values []any, read string, key ...any) error {
	applied, err := s.session.Session.Query(insert, values...).WithContext(ctx).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil || applied {
		return err
	}
	var currentTier, currentEntry *string
	var deleted *bool
	err = s.session.Session.Query(read, key...).WithContext(ctx).Consistency(gocql.Serial).
		Scan(&currentTier, &currentEntry, &deleted)
	if err != nil {
		return err
	}
	if currentTier == nil || *currentTier != tier || currentEntry == nil || *currentEntry != entry || deleted == nil || *deleted {
		return fmt.Errorf("scylla: RBAC projection belongs to a different or retired resource: %w", datastore.RBACError(rbac.ErrConflict))
	}
	return nil
}

func finishRBACRepair(ctx context.Context, tier string, revision uint64, clear func(context.Context, string, uint64) (bool, error)) error {
	applied, err := clear(ctx, tier, revision)
	if err != nil {
		return err
	}
	if !applied {
		// The same projection identity can recur after intervening revisions.
		// Only the original revision CAS can confirm this repair.
		return datastore.RBACError(rbac.ErrConflict)
	}
	return nil
}

func runRBACSteps[T any](ctx context.Context, steps []T, apply func(context.Context, T) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var next atomic.Uint64
	var workers sync.WaitGroup
	// Each resource keeps its operation ordering; only independent resources overlap.
	for range min(4, len(steps)) {
		workers.Go(func() {
			for ctx.Err() == nil {
				index := next.Add(1) - 1
				if index >= uint64(len(steps)) {
					return
				}
				if err := apply(ctx, steps[index]); err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	workers.Wait()
	return context.Cause(ctx)
}

type FindingType string

const (
	FindingMissing   FindingType = "missing"
	FindingDangling  FindingType = "dangling"
	FindingStale     FindingType = "stale"
	FindingDuplicate FindingType = "duplicate"
)

type RepairActionType string

const (
	RepairInsert RepairActionType = "insert"
	RepairUpdate RepairActionType = "update"
	RepairDelete RepairActionType = "delete"
)

type AuthoritativeResource struct {
	EnrollmentIncomplete bool      `json:"enrollmentIncomplete,omitempty"`
	RepositoryID         string    `json:"repositoryID,omitempty"`
	Kind                 string    `json:"kind"`
	UID                  string    `json:"uid"`
	Namespace            string    `json:"namespace,omitempty"`
	Name                 string    `json:"name"`
	ResourceVersion      string    `json:"resourceVersion"`
	CreationTimestamp    time.Time `json:"creationTimestamp"`
	SKU                  string    `json:"sku,omitempty"`
	ProductRefName       string    `json:"productRefName,omitempty"`
	// ResolvedPath is a CategoryTaxonomy's status.resolved.path (root to
	// self); it derives the category_ancestor_index rows.
	ResolvedPath []string `json:"resolvedPath,omitempty"`
	CategoryUIDs []string `json:"categoryUIDs,omitempty"`
}

type ProjectionRecord struct {
	Kind              string    `json:"kind,omitempty"`
	RepositoryID      string    `json:"repositoryID,omitempty"`
	Table             string    `json:"table"`
	UID               string    `json:"uid"`
	Namespace         string    `json:"namespace,omitempty"`
	Name              string    `json:"name,omitempty"`
	Bucket            string    `json:"bucket,omitempty"`
	CreationTimestamp time.Time `json:"creationTimestamp,omitempty"`
	SKU               string    `json:"sku,omitempty"`
	ProductRefName    string    `json:"productRefName,omitempty"`
	// Ancestor and Depth identify a category_ancestor_index row; Name is the
	// descendant and ResourceVersion the version that wrote it (informational,
	// not compared: status writes without Resolved leave it behind).
	Ancestor        string `json:"ancestor,omitempty"`
	Depth           int    `json:"depth,omitempty"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
	CategoryUID     string `json:"categoryUID,omitempty"`
	Shard           int8   `json:"shard,omitempty"`
}

type ProjectionSnapshot struct {
	Authoritative             []AuthoritativeResource          `json:"authoritative"`
	Projections               []ProjectionRecord               `json:"projections"`
	NamespaceRepositoryFences []NamespaceRepositoryFenceRepair `json:"namespaceRepositoryFences,omitempty"`
	retiredTargets            map[string]bool
	retiredTargetRows         []AuthoritativeResource
}

type NamespaceRepositoryFenceRepair struct {
	Namespace                  string `json:"namespace"`
	UID                        string `json:"uid"`
	RepositoryCreationEpoch    int64  `json:"repositoryCreationEpoch"`
	PendingRepositoryCreations int64  `json:"pendingRepositoryCreations"`
	Catalog                    bool   `json:"catalog,omitempty"`
}

type ProjectionFinding struct {
	Type       FindingType       `json:"type"`
	Kind       string            `json:"kind"`
	UID        string            `json:"uid"`
	Table      string            `json:"table"`
	Key        string            `json:"key"`
	Expected   *ProjectionRecord `json:"expected,omitempty"`
	Actual     *ProjectionRecord `json:"actual,omitempty"`
	Repairable bool              `json:"repairable"`
	Reason     string            `json:"reason,omitempty"`
}

type RepairAction struct {
	Type                      RepairActionType  `json:"type"`
	Kind                      string            `json:"kind"`
	UID                       string            `json:"uid"`
	ResourceNamespace         string            `json:"resourceNamespace,omitempty"`
	ResourceCreationTimestamp time.Time         `json:"resourceCreationTimestamp,omitempty"`
	ExpectedResourceVersion   string            `json:"expectedResourceVersion,omitempty"`
	RequireAbsentResource     bool              `json:"requireAbsentResource,omitempty"`
	RequireRetiredTargetUID   bool              `json:"requireRetiredTargetUid,omitempty"`
	Before                    *ProjectionRecord `json:"before,omitempty"`
	After                     *ProjectionRecord `json:"after,omitempty"`
}

type RepairPlan struct {
	ServiceAccountEnrollments []AuthoritativeResource          `json:"serviceAccountEnrollments,omitempty"`
	RetiredTargetRows         []AuthoritativeResource          `json:"retiredTargetRows,omitempty"`
	Findings                  []ProjectionFinding              `json:"findings"`
	Actions                   []RepairAction                   `json:"actions"`
	NamespaceRepositoryFences []NamespaceRepositoryFenceRepair `json:"namespaceRepositoryFences,omitempty"`
}

type RepairResult struct {
	PlannedActions            int                 `json:"plannedActions"`
	AppliedActions            int                 `json:"appliedActions"`
	PlannedRepositoryFences   int                 `json:"plannedRepositoryFences"`
	CompletedRepositoryFences int                 `json:"completedRepositoryFences"`
	Verification              RepairPlan          `json:"verification"`
	OriginalPlan              *RepairPlan         `json:"originalPlan,omitempty"`
	BlockedFindings           []ProjectionFinding `json:"blockedFindings,omitempty"`
	BlockedActions            []RepairAction      `json:"blockedActions,omitempty"`
}

var ErrProjectionRepairBlocked = fmt.Errorf("%w: projection repair partially applied or blocked; unresolved findings require attention", datastore.ErrRepairRequired)

type projectionRepairStore interface {
	RequireProductAlphaActivation(context.Context) error
	Snapshot(context.Context) (ProjectionSnapshot, error)
	LookupResource(context.Context, RepairAction) (*AuthoritativeResource, error)
	ApplyAction(context.Context, RepairAction) (bool, error)
	CompleteRepositoryRepairs(context.Context, []NamespaceRepositoryFenceRepair) error
	Close()
}

type ProjectionRepairService struct {
	store projectionRepairStore
}

// Translation repairs use serialized source/index coordinators, never generic
// snapshot actions that could overwrite concurrent source or binding authority.
func (s *ProjectionRepairService) translationAuditStore() (*scyllaDatastore, error) {
	if s == nil {
		return nil, errors.New("projection repair service is not initialized")
	}
	store, ok := s.store.(*scyllaProjectionRepairStore)
	if !ok || store == nil || store.session.Session == nil {
		return nil, errors.New("projection repair store cannot audit Translations")
	}
	return &scyllaDatastore{session: store.session, mutations: newMutationExecutor(nil)}, nil
}

func (s *ProjectionRepairService) RepairTranslationAuditTurn(ctx context.Context, namespace string, limit int) (datastore.TranslationAuditProgress, error) {
	if err := s.requireProductAlphaActivation(ctx); err != nil {
		return datastore.TranslationAuditProgress{}, err
	}
	store, err := s.translationAuditStore()
	if err != nil {
		return datastore.TranslationAuditProgress{}, err
	}
	return store.RepairTranslationAuditTurn(ctx, namespace, limit)
}

func OpenProjectionRepairService(cfg config.ScyllaConfig) (*ProjectionRepairService, error) {
	hosts, port := parseRepairHosts(cfg.Hosts)
	cluster := gocql.NewCluster(hosts...)
	cluster.Keyspace = cfg.Keyspace
	cluster.Consistency = gocql.Quorum
	cluster.DisableShardAwarePort = cfg.DisableShardAwarePort
	cluster.IgnorePeerAddr = cfg.IgnorePeerAddr
	if translator, ok := cfg.AddressTranslator.(gocql.AddressTranslator); ok {
		cluster.AddressTranslator = translator
	}
	if port > 0 {
		cluster.Port = port
	}
	if cfg.Username != "" {
		cluster.Authenticator = gocql.PasswordAuthenticator{Username: cfg.Username, Password: cfg.Password}
	}
	if cfg.TLS {
		cluster.SslOpts = &gocql.SslOptions{EnableHostVerification: true}
	}
	raw, err := cluster.CreateSession()
	if err != nil {
		return nil, fmt.Errorf("scylla projection repair: open session: %w", err)
	}
	return &ProjectionRepairService{store: &scyllaProjectionRepairStore{
		session:  gocqlx.NewSession(raw),
		raw:      raw,
		keyspace: cfg.Keyspace,
	}}, nil
}

func parseRepairHosts(hosts []string) ([]string, int) {
	parsed := make([]string, 0, len(hosts))
	port := 0
	for _, address := range hosts {
		address = strings.TrimSpace(address)
		host, rawPort, err := net.SplitHostPort(address)
		if err != nil {
			parsed = append(parsed, address)
			continue
		}
		parsed = append(parsed, host)
		if value, parseErr := strconv.Atoi(rawPort); parseErr == nil && value > 0 {
			port = value
		}
	}
	return parsed, port
}

func (s *ProjectionRepairService) Close() {
	if s != nil && s.store != nil {
		s.store.Close()
	}
}

func (s *ProjectionRepairService) Audit(ctx context.Context) (RepairPlan, error) {
	if s == nil || s.store == nil {
		return RepairPlan{}, errors.New("projection repair service is not initialized")
	}
	snapshot, err := s.store.Snapshot(ctx)
	if err != nil {
		return RepairPlan{}, err
	}
	return BuildRepairPlan(snapshot)
}

func (s *ProjectionRepairService) Apply(ctx context.Context, plan RepairPlan) (RepairResult, error) {
	if err := s.requireProductAlphaActivation(ctx); err != nil {
		return RepairResult{}, err
	}
	result := RepairResult{
		PlannedActions:          len(plan.Actions) + len(plan.RetiredTargetRows),
		PlannedRepositoryFences: len(plan.NamespaceRepositoryFences),
	}
	execution := plan
	execution.Findings = nil
	for _, finding := range plan.Findings {
		if finding.Repairable {
			execution.Findings = append(execution.Findings, finding)
		} else {
			result.BlockedFindings = append(result.BlockedFindings, finding)
		}
	}
	if len(result.BlockedFindings) != 0 {
		original := plan
		result.OriginalPlan = &original
	}
	// Validate every supplied action, including those that will be blocked.
	if err := ValidateRepairPlan(execution); err != nil {
		return result, err
	}
	if len(result.BlockedFindings) != 0 {
		blockers := append([]ProjectionFinding(nil), result.BlockedFindings...)
		blocked := make([]bool, len(plan.Actions))
		for changed := true; changed; {
			changed = false
			for i, action := range plan.Actions {
				if !blocked[i] && repairActionBlocked(action, blockers) {
					blocked[i], changed = true, true
					blockers = append(blockers, ProjectionFinding{
						Kind: action.Kind, UID: action.UID, Expected: action.After, Actual: action.Before,
					})
				}
			}
		}
		execution.Actions = nil
		for i, action := range plan.Actions {
			if blocked[i] {
				result.BlockedActions = append(result.BlockedActions, action)
			} else {
				execution.Actions = append(execution.Actions, action)
			}
		}
		// Global cleanup and fence completion require a clean audit.
		execution.RetiredTargetRows = nil
		execution.ServiceAccountEnrollments = nil
		execution.NamespaceRepositoryFences = nil
	}
	if err := ValidateRepairPlan(execution); err != nil {
		return result, err
	}
	plan = execution
	if len(plan.RetiredTargetRows) > 0 {
		cleaner, ok := s.store.(interface {
			CleanupRetiredTargetRows(context.Context, []AuthoritativeResource) error
		})
		if !ok {
			return result, errors.New("repair store cannot clean retired target rows")
		}
		if err := cleaner.CleanupRetiredTargetRows(ctx, plan.RetiredTargetRows); err != nil {
			return result, err
		}
		result.AppliedActions += len(plan.RetiredTargetRows)
	}
	for _, action := range plan.Actions {
		resource, err := s.store.LookupResource(ctx, action)
		if err != nil {
			return result, fmt.Errorf("guard %s %s/%s: %w", action.Type, action.Kind, action.UID, err)
		}
		if action.RequireAbsentResource {
			if resource != nil {
				return result, fmt.Errorf("guard %s %s/%s: authoritative resource appeared concurrently", action.Type, action.Kind, action.UID)
			}
		} else {
			if resource == nil {
				return result, fmt.Errorf("guard %s %s/%s: authoritative resource disappeared concurrently", action.Type, action.Kind, action.UID)
			}
			if resource.ResourceVersion != action.ExpectedResourceVersion {
				return result, fmt.Errorf(
					"guard %s %s/%s: resource version changed from %q to %q",
					action.Type, action.Kind, action.UID, action.ExpectedResourceVersion, resource.ResourceVersion,
				)
			}
		}
		applied, err := s.store.ApplyAction(ctx, action)
		if err != nil {
			return result, fmt.Errorf("apply %s to %s: %w", action.Type, actionTable(action), err)
		}
		if !applied {
			return result, fmt.Errorf("apply %s to %s: conditional mutation was not applied", action.Type, actionTable(action))
		}
		result.AppliedActions++
	}

	if len(plan.ServiceAccountEnrollments) > 0 {
		completer, ok := s.store.(interface {
			CompleteServiceAccountEnrollments(context.Context, []AuthoritativeResource) error
		})
		if !ok {
			return result, errors.New("repair store cannot complete ServiceAccount enrollment")
		}
		if err := completer.CompleteServiceAccountEnrollments(ctx, plan.ServiceAccountEnrollments); err != nil {
			return result, err
		}
	}
	verification, err := s.Audit(ctx)
	if err != nil {
		return result, fmt.Errorf("post-repair audit: %w", err)
	}
	if len(result.BlockedFindings) != 0 {
		result.Verification = verification
		return result, ErrProjectionRepairBlocked
	}
	if len(verification.Findings) != 0 || len(verification.ServiceAccountEnrollments) != 0 {
		result.Verification = verification
		return result, fmt.Errorf("post-repair verification found %d projection inconsistencies", len(verification.Findings))
	}
	if err := s.store.CompleteRepositoryRepairs(ctx, plan.NamespaceRepositoryFences); err != nil {
		return result, fmt.Errorf("complete repository repair fences: %w", err)
	}
	result.CompletedRepositoryFences = len(plan.NamespaceRepositoryFences)
	verification, err = s.Audit(ctx)
	if err != nil {
		return result, fmt.Errorf("final post-repair audit: %w", err)
	}
	result.Verification = verification
	if len(verification.Findings) != 0 || len(verification.NamespaceRepositoryFences) != 0 {
		return result, fmt.Errorf(
			"post-repair verification found %d projection inconsistencies and %d retained namespace repository fences",
			len(verification.Findings),
			len(verification.NamespaceRepositoryFences),
		)
	}
	if marker, ok := s.store.(interface{ MarkCategoryProductProjectionReady(context.Context) error }); ok {
		if err := marker.MarkCategoryProductProjectionReady(ctx); err != nil {
			return result, fmt.Errorf("mark category product projection ready: %w", err)
		}
	}
	if marker, ok := s.store.(interface{ MarkRepositoryCatalogProjectionReady(context.Context) error }); ok {
		if err := marker.MarkRepositoryCatalogProjectionReady(ctx); err != nil {
			return result, fmt.Errorf("mark repository catalog projection ready: %w", err)
		}
	}
	return result, nil
}

func repairActionBlocked(action RepairAction, findings []ProjectionFinding) bool {
	for _, finding := range findings {
		if finding.Kind == "" || finding.UID == "" || (finding.Expected == nil && finding.Actual == nil) {
			return true
		}
		if finding.Kind == action.Kind && finding.UID == action.UID {
			return true
		}
		for _, conflict := range []*ProjectionRecord{finding.Expected, finding.Actual} {
			if conflict == nil {
				continue
			}
			if conflict.resourceKind() == action.Kind && conflict.UID == action.UID {
				return true
			}
			for _, row := range []*ProjectionRecord{action.Before, action.After} {
				if row == nil {
					continue
				}
				if conflict.Table == row.Table && conflict.Key() == row.Key() {
					return true
				}
				if conflict.resourceKind() == action.Kind && conflict.Namespace == row.Namespace &&
					((conflict.Name != "" && conflict.Name == row.Name) ||
						(conflict.SKU != "" && conflict.SKU == row.SKU)) {
					return true
				}
				if finding.Kind == "Namespace" && conflict.Name != "" && conflict.Name == row.Namespace {
					return true
				}
			}
		}
	}
	return false
}

func BuildRepairPlan(snapshot ProjectionSnapshot) (RepairPlan, error) {
	if err := validateSnapshot(snapshot); err != nil {
		return RepairPlan{}, err
	}
	fences := append([]NamespaceRepositoryFenceRepair(nil), snapshot.NamespaceRepositoryFences...)
	sort.Slice(fences, func(i, j int) bool {
		if fences[i].Namespace != fences[j].Namespace {
			return fences[i].Namespace < fences[j].Namespace
		}
		if fences[i].UID != fences[j].UID {
			return fences[i].UID < fences[j].UID
		}
		return !fences[i].Catalog && fences[j].Catalog
	})

	resources := make(map[string]AuthoritativeResource, len(snapshot.Authoritative))
	expectedByKey := make(map[string]ProjectionRecord)
	expectedByOwner := make(map[string][]ProjectionRecord)
	for _, resource := range snapshot.Authoritative {
		resources[resourceKey(resource.Kind, resource.UID)] = resource
		for _, projection := range expectedProjections(resource) {
			key := projectionMapKey(projection)
			if owner, exists := expectedByKey[key]; exists && owner.UID != projection.UID {
				return RepairPlan{}, fmt.Errorf(
					"authoritative conflict: %s key %q is claimed by %s and %s",
					projection.Table, projection.Key(), owner.UID, projection.UID,
				)
			}
			expectedByKey[key] = projection
			ownerKey := projectionOwnerKey(resource.Kind, projection.Table, projection.UID)
			expectedByOwner[ownerKey] = append(expectedByOwner[ownerKey], projection)
		}
	}

	actualByKey := make(map[string]ProjectionRecord, len(snapshot.Projections))
	productListingsByUID := make(map[string]bool)
	for _, projection := range snapshot.Projections {
		key := projectionMapKey(projection)
		if _, exists := actualByKey[key]; exists {
			return RepairPlan{}, fmt.Errorf("snapshot contains duplicate physical projection key %s/%s", projection.Table, projection.Key())
		}
		actualByKey[key] = projection
		if projection.Table == productsByNamespaceShard {
			productListingsByUID[projection.UID] = true
		}
	}

	plan := RepairPlan{
		NamespaceRepositoryFences: fences,
		RetiredTargetRows:         append([]AuthoritativeResource(nil), snapshot.retiredTargetRows...),
	}
	for _, row := range plan.RetiredTargetRows {
		actual := ProjectionRecord{
			Table: authoritativeTable(row.Kind), UID: row.UID, Namespace: row.Namespace,
			Name: row.Name, CreationTimestamp: row.CreationTimestamp, ResourceVersion: row.ResourceVersion,
		}
		repairable := row.Kind != "Product"
		reason := "authoritative row belongs to a permanently retired target UID"
		if !repairable {
			reason = "retired Product compatibility rows require fenced recovery; automatic cleanup is unavailable"
		}
		plan.Findings = append(plan.Findings, finding(FindingDangling, row.Kind, row.UID,
			ProjectionRecord{}, actual, repairable, reason))
	}
	for _, resource := range snapshot.Authoritative {
		if resource.Kind == "ServiceAccount" && resource.EnrollmentIncomplete {
			plan.ServiceAccountEnrollments = append(plan.ServiceAccountEnrollments, resource)
		}
	}
	sort.Slice(plan.ServiceAccountEnrollments, func(i, j int) bool {
		return plan.ServiceAccountEnrollments[i].Name < plan.ServiceAccountEnrollments[j].Name
	})
	for key, expected := range expectedByKey {
		resource := resources[resourceKey(expected.resourceKind(), expected.UID)]
		actual, exists := actualByKey[key]
		switch {
		case !exists:
			repairable := !categoryTaxonomyLocatorRequiresMaintenance(expected.Table)
			reason := "projection row is absent"
			if !repairable {
				reason = "CategoryTaxonomy locators are repaired by fenced locator maintenance"
			}
			if expected.Table == productsByNamespaceShard {
				repairable = false
				reason = "Product namespace-shard listing insertion requires integrated production proof of namespace incarnation, authority identity, and mutation fencing"
				if productListingsByUID[expected.UID] {
					reason = "a conflicting Product listing exists at another key; conflict resolution requires integrated production proof and cannot insert or delete listings"
				}
			}
			if expected.Table == "products_by_identity" {
				repairable = false
				reason = "Product name projection requires fenced recovery"
			}
			if expected.Table == "products_by_uid" {
				repairable = false
				reason = "Product UID projection requires fenced recovery"
			}
			if expected.Table == categoryAncestorIndexTable {
				repairable = false
				reason = "category ancestor insertion requires a cross-table mutation fence"
			}
			plan.Findings = append(plan.Findings, finding(FindingMissing, resource.Kind, expected.UID, expected, ProjectionRecord{}, repairable, reason))
			if repairable {
				plan.Actions = append(plan.Actions, insertAction(resource, expected))
			}
		case actual.UID == expected.UID && !actual.Equal(expected):
			repairable := !categoryTaxonomyLocatorRequiresMaintenance(expected.Table)
			reason := "projection values do not match the authoritative row"
			if !repairable {
				reason = "CategoryTaxonomy locators are repaired by fenced locator maintenance"
			}
			if actual.Table == productsByNamespaceShard {
				repairable = false
				reason = "stale Product listing must be preserved; listing updates require integrated production proof and mutation fencing"
			}
			if actual.Table == "products_by_identity" {
				repairable = false
				reason = "Product name projection requires fenced recovery"
			}
			if actual.Table == "products_by_uid" {
				repairable = false
				reason = "Product UID projection requires fenced recovery"
			}
			plan.Findings = append(plan.Findings, finding(FindingStale, resource.Kind, expected.UID, expected, actual, repairable, reason))
			if repairable {
				plan.Actions = append(plan.Actions, updateAction(resource, actual, expected))
			}
		case actual.UID != expected.UID:
			competingKind := actual.resourceKind()
			competing, competingExists := resources[resourceKey(competingKind, actual.UID)]
			competingClaimsKey := false
			if competingExists {
				for _, candidate := range expectedByOwner[projectionOwnerKey(competing.Kind, actual.Table, actual.UID)] {
					if projectionMapKey(candidate) == key {
						competingClaimsKey = true
						break
					}
				}
			}
			repairable := !competingClaimsKey && projectionDeleteRepairable(actual.Table)
			reason := "projection key points to a different resource"
			if competingClaimsKey {
				reason = "a valid competing authoritative resource claims this unique key"
			} else if categoryTaxonomyLocatorRequiresMaintenance(actual.Table) {
				reason = "CategoryTaxonomy locators are repaired by fenced locator maintenance"
			} else if !projectionDeleteRepairable(actual.Table) {
				reason = "projection participates in write reservation and cannot be deleted safely online"
			}
			if actual.Table == categoryAncestorIndexTable && !competingClaimsKey {
				repairable = false
				reason = "category ancestor deletion requires a cross-table mutation fence"
			}
			if actual.Table == productsByNamespaceShard {
				repairable = false
				reason = "conflicting Product listing must be preserved; conflict resolution requires integrated production proof and cannot insert or delete listings"
			}
			plan.Findings = append(plan.Findings, finding(FindingStale, resource.Kind, expected.UID, expected, actual, repairable, reason))
			if repairable {
				if !competingExists {
					competing = AuthoritativeResource{Kind: competingKind, UID: actual.UID, Namespace: actual.Namespace}
				}
				plan.Actions = append(plan.Actions, deleteAction(competing, competingExists, actual))
				plan.Actions = append(plan.Actions, insertAction(resource, expected))
			}
		}
	}

	for key, actual := range actualByKey {
		expectedAtKey, expectedKeyExists := expectedByKey[key]
		if expectedKeyExists {
			if expectedAtKey.UID == actual.UID {
				continue
			}
			continue
		}
		kind := actual.resourceKind()
		resource, exists := resources[resourceKey(kind, actual.UID)]
		if !exists {
			retired := snapshot.retiredTargets[resourceKey(kind, actual.UID)]
			repairable := !categoryTaxonomyLocatorRequiresMaintenance(actual.Table) &&
				(retired || (projectionDeleteRepairable(actual.Table) && actual.Table != productsByNamespaceShard))
			reason := "projection owner has no authoritative row"
			if retired {
				reason = "projection owner UID is permanently retired"
			}
			if !repairable && categoryTaxonomyLocatorRequiresMaintenance(actual.Table) {
				reason = "CategoryTaxonomy locators are repaired by fenced locator maintenance"
			} else if !repairable && actual.Table == categoryAncestorIndexTable {
				reason = "category ancestor deletion requires a cross-table mutation fence"
			} else if !repairable && actual.Table == productsByNamespaceShard {
				reason = "Product listing deletion requires integrated production proof and mutation fencing"
			} else if !repairable {
				reason = "projection may be an in-flight write reservation and cannot be deleted safely online"
			}
			if actual.Table == categoryAncestorIndexTable {
				repairable = false
				reason = "category ancestor deletion requires a cross-table mutation fence"
			}
			if actual.Table == productsByNamespaceShard {
				repairable = false
				reason = "Product listing without authority may be an in-flight write; deletion requires integrated production proof of namespace incarnation, authority absence, and mutation fencing"
			}
			if actual.Table == "products_by_identity" {
				repairable = false
				reason = "Product name projection requires fenced recovery"
			}
			if actual.Table == "products_by_uid" {
				repairable = false
				reason = "Product UID projection requires fenced recovery"
			}
			plan.Findings = append(plan.Findings, finding(FindingDangling, kind, actual.UID, ProjectionRecord{}, actual, repairable, reason))
			if repairable {
				action := deleteAction(AuthoritativeResource{Kind: kind, UID: actual.UID}, false, actual)
				action.RequireRetiredTargetUID = retired
				plan.Actions = append(plan.Actions, action)
			}
			continue
		}
		owned := expectedByOwner[projectionOwnerKey(kind, actual.Table, actual.UID)]
		findingType := FindingStale
		reason := "projection key does not match the authoritative row"
		for _, expected := range owned {
			if candidate, ok := actualByKey[projectionMapKey(expected)]; ok && candidate.Equal(expected) {
				findingType = FindingDuplicate
				reason = "a valid projection exists at the authoritative key"
				break
			}
		}
		repairable := projectionDeleteRepairable(actual.Table)
		if !repairable {
			if categoryTaxonomyLocatorRequiresMaintenance(actual.Table) {
				reason = "CategoryTaxonomy locators are repaired by fenced locator maintenance"
			} else {
				reason = "projection participates in write reservation and cannot be deleted safely online"
			}
		}
		if actual.Table == productsByNamespaceShard {
			repairable = false
			reason = "conflicting or duplicate Product listing must be preserved; deletion requires integrated production proof and mutation fencing"
		}
		expectedForFinding := firstProjection(owned)
		if actual.Table == "category_ancestor_index" {
			// One category owns several index rows; key the finding by the
			// stale row rather than an arbitrary owned one.
			findingType, expectedForFinding = FindingStale, ProjectionRecord{}
			repairable = false
			reason = "category ancestor deletion requires a cross-table mutation fence"
		}
		plan.Findings = append(plan.Findings, finding(findingType, kind, actual.UID, expectedForFinding, actual, repairable, reason))
		if repairable {
			plan.Actions = append(plan.Actions, deleteAction(resource, true, actual))
		}
	}

	sort.Slice(plan.Findings, func(i, j int) bool {
		left, right := plan.Findings[i], plan.Findings[j]
		return strings.Join([]string{left.Table, left.Key, string(left.Type), left.UID}, "\x00") <
			strings.Join([]string{right.Table, right.Key, string(right.Type), right.UID}, "\x00")
	})
	sort.SliceStable(plan.Actions, func(i, j int) bool {
		left, right := plan.Actions[i], plan.Actions[j]
		leftOrder, rightOrder := actionOrder(left.Type), actionOrder(right.Type)
		if leftOrder != rightOrder {
			return leftOrder < rightOrder
		}
		return strings.Join([]string{actionTable(left), actionKey(left), left.UID}, "\x00") <
			strings.Join([]string{actionTable(right), actionKey(right), right.UID}, "\x00")
	})
	return plan, nil
}

func ValidateRepairPlan(plan RepairPlan) error {
	for _, row := range plan.RetiredTargetRows {
		if authoritativeTable(row.Kind) == "" || row.Namespace == "" || row.CreationTimestamp.IsZero() {
			return errors.New("invalid retired target row cleanup")
		}
		if _, err := gocql.ParseUUID(row.UID); err != nil {
			return err
		}
	}
	for _, account := range plan.ServiceAccountEnrollments {
		if account.Kind != "ServiceAccount" || account.Name == "" || account.ResourceVersion == "" || account.CreationTimestamp.IsZero() || !account.EnrollmentIncomplete {
			return errors.New("invalid ServiceAccount enrollment repair")
		}
		if _, err := gocql.ParseUUID(account.UID); err != nil {
			return err
		}
	}
	for i, finding := range plan.Findings {
		if !finding.Repairable {
			if finding.Table == categoryAncestorIndexTable {
				return fmt.Errorf("%w: finding %d for %s/%s: %s", datastore.ErrRepairRequired, i, finding.Table, finding.Key, finding.Reason)
			}
			return fmt.Errorf("finding %d for %s/%s is not automatically repairable: %s", i, finding.Table, finding.Key, finding.Reason)
		}
	}
	seenFences := make(map[string]struct{}, len(plan.NamespaceRepositoryFences))
	for i, fence := range plan.NamespaceRepositoryFences {
		if err := validateNamespaceRepositoryFence(fence); err != nil {
			return fmt.Errorf("namespace repository fence %d: %w", i, err)
		}
		key := fmt.Sprintf("%s/%t", fence.UID, fence.Catalog)
		if _, exists := seenFences[key]; exists {
			return fmt.Errorf("namespace repository fence %d duplicates uid %q", i, fence.UID)
		}
		seenFences[key] = struct{}{}
	}
	for i, action := range plan.Actions {
		if action.Type != RepairInsert && action.Type != RepairUpdate && action.Type != RepairDelete {
			return fmt.Errorf("action %d has invalid type %q", i, action.Type)
		}
		if action.Kind == "" || action.UID == "" {
			return fmt.Errorf("action %d requires kind and uid", i)
		}
		if _, err := gocql.ParseUUID(action.UID); err != nil {
			return fmt.Errorf("action %d has invalid uid %q", i, action.UID)
		}
		if action.RequireAbsentResource && action.ExpectedResourceVersion != "" {
			return fmt.Errorf("action %d cannot require both an absent resource and a resource version", i)
		}
		if !action.RequireAbsentResource && action.ExpectedResourceVersion == "" {
			return fmt.Errorf("action %d requires an expected resource version", i)
		}
		if action.RequireRetiredTargetUID && (action.Type != RepairDelete || !action.RequireAbsentResource || authoritativeTable(action.Kind) == "") {
			return fmt.Errorf("action %d requires a retired catalog target and an absent-resource delete", i)
		}
		switch action.Type {
		case RepairInsert:
			if action.After == nil || action.Before != nil {
				return fmt.Errorf("action %d insert requires only an after projection", i)
			}
			if action.RequireAbsentResource {
				return fmt.Errorf("action %d insert requires an authoritative resource", i)
			}
		case RepairUpdate:
			if action.Before == nil || action.After == nil {
				return fmt.Errorf("action %d update requires before and after projections", i)
			}
			if action.Before.Table != action.After.Table {
				return fmt.Errorf("action %d update cannot change projection tables", i)
			}
			if action.Before.UID != action.After.UID || action.Before.Key() != action.After.Key() ||
				action.Before.resourceKind() != action.After.resourceKind() {
				return fmt.Errorf("action %d update cannot change projection identity", i)
			}
		case RepairDelete:
			if action.Before == nil || action.After != nil {
				return fmt.Errorf("action %d delete requires only a before projection", i)
			}
		}
		projection := action.Before
		if projection == nil {
			projection = action.After
		}
		if projection == nil || !knownProjectionTable(projection.Table) {
			return fmt.Errorf("action %d has an invalid projection table", i)
		}
		if categoryTaxonomyLocatorRequiresMaintenance(projection.Table) {
			return fmt.Errorf("action %d must be repaired by fenced CategoryTaxonomy locator maintenance", i)
		}
		if action.Type == RepairDelete && projection.Table == categoryAncestorIndexTable {
			return fmt.Errorf("%w: action %d cannot delete category ancestor rows without a cross-table mutation fence", datastore.ErrRepairRequired, i)
		}
		if projection.Table == productsByNamespaceShard && action.Type != RepairInsert {
			return fmt.Errorf("%w: action %d cannot modify or delete Product listing rows", datastore.ErrRepairRequired, i)
		}
		if projection.Table == productsByNamespaceShard && (action.ResourceNamespace == "" ||
			action.ResourceCreationTimestamp.IsZero() || projection.Namespace != action.ResourceNamespace ||
			!projection.CreationTimestamp.Equal(action.ResourceCreationTimestamp) ||
			projection.Shard != productNamespaceShard(action.UID) || projection.Name == "") {
			return fmt.Errorf("action %d Product listing does not match the authority identity", i)
		}
		if action.Type == RepairDelete && !projectionDeleteRepairable(projection.Table) && !action.RequireRetiredTargetUID {
			return fmt.Errorf("action %d cannot delete reservation projection %s safely online", i, projection.Table)
		}
		if projection.Table == "products_by_identity" {
			return fmt.Errorf("%w: action %d requires fenced Product name maintenance", datastore.ErrRepairRequired, i)
		}
		if projection.Table == "products_by_uid" {
			return fmt.Errorf("%w: action %d requires fenced Product UID maintenance", datastore.ErrRepairRequired, i)
		}
		if projection.UID != action.UID {
			return fmt.Errorf("action %d uid does not match its projection owner", i)
		}
		if projection.resourceKind() != action.Kind {
			return fmt.Errorf("action %d kind does not match projection table %s", i, projection.Table)
		}
		if action.Type == RepairInsert && projection.Table == categoryAncestorIndexTable &&
			projection.ResourceVersion != action.ExpectedResourceVersion {
			return fmt.Errorf("action %d category ancestor version does not match authority", i)
		}
		if action.Type == RepairInsert && projection.Table == categoryAncestorIndexTable {
			return fmt.Errorf("%w: action %d cannot insert category ancestor rows without a cross-table mutation fence", datastore.ErrRepairRequired, i)
		}
	}
	return nil
}

func validateSnapshot(snapshot ProjectionSnapshot) error {
	seenResources := make(map[string]struct{}, len(snapshot.Authoritative))
	namespacesByUID := make(map[string]AuthoritativeResource)
	for i, resource := range snapshot.Authoritative {
		if resource.Kind == "" || resource.UID == "" || resource.Name == "" || resource.ResourceVersion == "" || resource.CreationTimestamp.IsZero() {
			return fmt.Errorf("authoritative resource %d is missing kind, uid, name, version, or creation timestamp", i)
		}
		if _, err := gocql.ParseUUID(resource.UID); err != nil {
			return fmt.Errorf("authoritative resource %s has invalid uid %q", resource.Kind, resource.UID)
		}
		if resource.Kind != "Namespace" && resource.Kind != "ServiceAccount" && resource.Namespace == "" {
			return fmt.Errorf("authoritative resource %s/%s requires namespace", resource.Kind, resource.UID)
		}
		key := resourceKey(resource.Kind, resource.UID)
		if _, exists := seenResources[key]; exists {
			return fmt.Errorf("duplicate authoritative resource %s", key)
		}
		seenResources[key] = struct{}{}
		if resource.Kind == "Namespace" {
			namespacesByUID[resource.UID] = resource
		}
	}
	for i, projection := range snapshot.Projections {
		if projection.Table == "" || projection.UID == "" || !knownProjectionTable(projection.Table) {
			return fmt.Errorf("projection %d has invalid table or uid", i)
		}
		if _, err := gocql.ParseUUID(projection.UID); err != nil {
			return fmt.Errorf("projection %d has invalid uid %q", i, projection.UID)
		}
		if projection.Table == repositoryResourcesTable {
			if projection.Kind == "" || projection.Shard < 0 || projection.Shard >= categoryProductShardCount {
				return fmt.Errorf("projection %d has invalid membership kind or shard", i)
			}
			if _, err := gocql.ParseUUID(projection.RepositoryID); err != nil {
				return fmt.Errorf("projection %d has invalid repository uid", i)
			}
		}
	}
	seenFences := make(map[string]struct{}, len(snapshot.NamespaceRepositoryFences))
	for i, fence := range snapshot.NamespaceRepositoryFences {
		if err := validateNamespaceRepositoryFence(fence); err != nil {
			return fmt.Errorf("namespace repository fence %d: %w", i, err)
		}
		namespace, exists := namespacesByUID[fence.UID]
		if (!exists && !fence.Catalog) || (exists && namespace.Name != fence.Namespace) {
			return fmt.Errorf("namespace repository fence %d does not match an authoritative namespace", i)
		}
		key := fmt.Sprintf("%s/%t", fence.UID, fence.Catalog)
		if _, exists := seenFences[key]; exists {
			return fmt.Errorf("namespace repository fence %d duplicates uid %q", i, fence.UID)
		}
		seenFences[key] = struct{}{}
	}
	return nil
}

func validateNamespaceRepositoryFence(fence NamespaceRepositoryFenceRepair) error {
	if fence.Namespace == "" || fence.UID == "" {
		return errors.New("requires namespace and uid")
	}
	if _, err := gocql.ParseUUID(fence.UID); err != nil {
		return fmt.Errorf("has invalid uid %q", fence.UID)
	}
	if fence.RepositoryCreationEpoch < 0 {
		return errors.New("requires a non-negative repository creation epoch")
	}
	if fence.PendingRepositoryCreations <= 0 {
		return errors.New("requires positive pending repository creations")
	}
	if fence.Catalog && fence.PendingRepositoryCreations != 1 {
		return errors.New("catalog fence requires exactly one pending reservation")
	}
	return nil
}

func expectedProjections(resource AuthoritativeResource) (result []ProjectionRecord) {
	defer func() {
		if resource.RepositoryID != "" && authoritativeTable(resource.Kind) != "" {
			result = append(result, ProjectionRecord{
				Table: repositoryResourcesTable, Kind: resource.Kind, UID: resource.UID, RepositoryID: resource.RepositoryID,
				Namespace: resource.Namespace, Name: resource.Name, CreationTimestamp: resource.CreationTimestamp, Shard: categoryProductShard(resource.UID),
			})
		}
	}()
	base := ProjectionRecord{
		UID: resource.UID, Namespace: resource.Namespace, Name: resource.Name,
		CreationTimestamp: resource.CreationTimestamp, Bucket: resource.CreationTimestamp.UTC().Format("2006-01"),
		SKU: resource.SKU, ProductRefName: resource.ProductRefName, ResourceVersion: resource.ResourceVersion,
	}
	switch resource.Kind {
	case "ServiceAccount":
		uid, bucket := base, base
		uid.Table, bucket.Table = "service_accounts_by_cluster_uid", "service_accounts_by_cluster_bucket"
		return []ProjectionRecord{uid, bucket}
	case "Namespace":
		name, bucket := base, base
		name.Table = "namespaces_by_name"
		bucket.Table = "namespaces_by_bucket"
		return []ProjectionRecord{name, bucket}
	case "Repository":
		namespace, global, forward, reverse := base, base, base, base
		namespace.Table = "repositories_by_namespace"
		global.Table = "repositories_by_bucket"
		forward.Table = "namespace_mappings"
		reverse.Table = "namespace_mappings_by_repository"
		return []ProjectionRecord{namespace, global, forward, reverse}
	case "Product":
		result := catalogProjections(base, "products_by_identity", "products_by_uid")
		listing := base
		listing.Table, listing.Shard = productsByNamespaceShard, productNamespaceShard(resource.UID)
		result = append(result, listing)
		return result
	case "CategoryTaxonomy":
		result := catalogProjections(base, "category_taxonomies_by_name", "category_taxonomies_by_uid")
		rows, err := datastore.CategoryAncestorRows(resource.Name, resource.ResolvedPath)
		if err != nil {
			// An unrepresentable path owns no rows; admission bounds depth.
			return result
		}
		for _, row := range rows {
			index := base
			index.Table = "category_ancestor_index"
			index.Ancestor, index.Depth = row.Ancestor, row.Depth
			index.ResourceVersion = resource.ResourceVersion
			result = append(result, index)
		}
		return result
	case "Collection":
		return catalogProjections(base, "collections_by_name", "collections_by_uid")
	case "File":
		return catalogProjections(base, "files_by_name", "files_by_uid")
	case "ProductVariant":
		result := catalogProjections(base, "product_variants_by_name", "product_variants_by_uid")
		if resource.SKU != "" {
			sku := base
			sku.Table = "product_variants_by_sku"
			result = append(result, sku)
		}
		if resource.ProductRefName != "" {
			ref := base
			ref.Table = "product_variants_by_product_ref"
			result = append(result, ref)
		}
		return result
	default:
		return nil
	}
}

func catalogProjections(base ProjectionRecord, nameTable, uidTable string) []ProjectionRecord {
	name, uid := base, base
	name.Table = nameTable
	uid.Table = uidTable
	return []ProjectionRecord{name, uid}
}

func (p ProjectionRecord) Key() string {
	ts := p.CreationTimestamp.UTC().Format(time.RFC3339Nano)
	if p.Table == repositoryResourcesTable {
		return strings.Join([]string{p.RepositoryID, strconv.Itoa(int(p.Shard)), p.Kind, p.UID}, "/")
	}
	switch p.Table {
	case "service_accounts_by_cluster_uid":
		return p.UID
	case "service_accounts_by_cluster_bucket":
		return strings.Join([]string{p.Bucket, ts, p.UID}, "/")
	case "namespaces_by_name":
		return p.Name
	case "namespaces_by_bucket":
		return strings.Join([]string{p.Bucket, ts, p.UID}, "/")
	case "repositories_by_namespace":
		return strings.Join([]string{p.Namespace, p.Bucket, ts, p.UID}, "/")
	case "repositories_by_bucket":
		return strings.Join([]string{p.Bucket, ts, p.UID}, "/")
	case productsByNamespaceShard:
		return strings.Join([]string{p.Namespace, strconv.Itoa(int(p.Shard)), ts, p.UID}, "/")
	case "namespace_mappings":
		return p.Namespace + "/" + p.Name
	case "namespace_mappings_by_repository":
		return p.UID
	case "products_by_identity", "category_taxonomies_by_name", "collections_by_name", "product_variants_by_name", "files_by_name":
		return p.Namespace + "/" + p.Name
	case "products_by_uid", "category_taxonomies_by_uid", "collections_by_uid", "product_variants_by_uid", "files_by_uid":
		return p.UID
	case "product_variants_by_sku":
		return p.Namespace + "/" + p.SKU
	case "product_variants_by_product_ref":
		return strings.Join([]string{p.Namespace, p.ProductRefName, ts, p.UID}, "/")
	case "category_ancestor_index":
		return strings.Join([]string{p.Namespace, p.Ancestor, strconv.Itoa(p.Depth), p.Name}, "/")
	case "category_products_by_category":
		return strings.Join([]string{p.Namespace, p.CategoryUID, strconv.Itoa(int(p.Shard)), ts, p.UID}, "/")
	case "category_products_by_product":
		return strings.Join([]string{p.Namespace, p.UID, p.CategoryUID}, "/")
	default:
		return ""
	}
}

func (p ProjectionRecord) Equal(other ProjectionRecord) bool {
	if p.Table != other.Table || p.UID != other.UID {
		return false
	}
	if p.Table == repositoryResourcesTable {
		return p.Kind == other.Kind && p.RepositoryID == other.RepositoryID && p.Shard == other.Shard && p.Namespace == other.Namespace &&
			p.Name == other.Name && p.CreationTimestamp.Equal(other.CreationTimestamp)
	}
	switch p.Table {
	case "service_accounts_by_cluster_uid":
		return p.Name == other.Name && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "service_accounts_by_cluster_bucket":
		return p.Name == other.Name && p.Bucket == other.Bucket && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "namespaces_by_name":
		return p.Name == other.Name
	case "namespaces_by_bucket":
		return p.Bucket == other.Bucket && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "repositories_by_namespace":
		return p.Namespace == other.Namespace && p.Bucket == other.Bucket && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "repositories_by_bucket":
		return p.Bucket == other.Bucket && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case productsByNamespaceShard:
		return p.Namespace == other.Namespace && p.Shard == other.Shard && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "namespace_mappings", "namespace_mappings_by_repository":
		return p.Namespace == other.Namespace && p.Name == other.Name
	case "products_by_identity", "category_taxonomies_by_name", "collections_by_name", "product_variants_by_name", "files_by_name":
		return p.Namespace == other.Namespace && p.Name == other.Name && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "products_by_uid", "category_taxonomies_by_uid", "collections_by_uid", "product_variants_by_uid", "files_by_uid":
		return p.Namespace == other.Namespace && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "product_variants_by_sku":
		return p.Namespace == other.Namespace && p.SKU == other.SKU && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "product_variants_by_product_ref":
		return p.Namespace == other.Namespace && p.ProductRefName == other.ProductRefName && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "category_ancestor_index":
		return p.Namespace == other.Namespace && p.Ancestor == other.Ancestor && p.Depth == other.Depth && p.Name == other.Name
	case "category_products_by_category":
		return p.Namespace == other.Namespace && p.CategoryUID == other.CategoryUID && p.Shard == other.Shard && p.CreationTimestamp.Equal(other.CreationTimestamp)
	case "category_products_by_product":
		return p.Namespace == other.Namespace && p.CategoryUID == other.CategoryUID && p.Shard == other.Shard
	default:
		return false
	}
}

var projectionTableKinds = map[string]string{
	productsByNamespaceShard:             "Product",
	"service_accounts_by_cluster_uid":    "ServiceAccount",
	"service_accounts_by_cluster_bucket": "ServiceAccount",
	"files_by_name":                      "File",
	"files_by_uid":                       "File",
	"namespaces_by_name":                 "Namespace",
	"namespaces_by_bucket":               "Namespace",
	"repositories_by_namespace":          "Repository",
	"repositories_by_bucket":             "Repository",
	"namespace_mappings":                 "Repository",
	"namespace_mappings_by_repository":   "Repository",
	"products_by_identity":               "Product",
	"products_by_uid":                    "Product",
	"category_taxonomies_by_name":        "CategoryTaxonomy",
	"category_taxonomies_by_uid":         "CategoryTaxonomy",
	"category_ancestor_index":            "CategoryTaxonomy",
	"collections_by_name":                "Collection",
	"collections_by_uid":                 "Collection",
	"product_variants_by_name":           "ProductVariant",
	"product_variants_by_uid":            "ProductVariant",
	"product_variants_by_sku":            "ProductVariant",
	"product_variants_by_product_ref":    "ProductVariant",
}

func projectionKind(table string) string {
	return projectionTableKinds[table]
}

func (p ProjectionRecord) resourceKind() string {
	if p.Table == repositoryResourcesTable {
		return p.Kind
	}
	return projectionKind(p.Table)
}

func knownProjectionTable(table string) bool {
	if table == repositoryResourcesTable {
		return true
	}
	_, known := projectionTableKinds[table]
	return known
}

func resourceKey(kind, uid string) string {
	return kind + "\x00" + uid
}

func projectionMapKey(projection ProjectionRecord) string {
	return projection.Table + "\x00" + projection.Key()
}

func projectionOwnerKey(kind, table, uid string) string {
	return strings.Join([]string{kind, table, uid}, "\x00")
}

func finding(kind FindingType, resourceKind, uid string, expected, actual ProjectionRecord, repairable bool, reason string) ProjectionFinding {
	result := ProjectionFinding{
		Type: kind, Kind: resourceKind, UID: uid, Repairable: repairable, Reason: reason,
	}
	if expected.Table != "" {
		copy := expected
		result.Expected = &copy
		result.Table = expected.Table
		result.Key = expected.Key()
	}
	if actual.Table != "" {
		copy := actual
		result.Actual = &copy
		if result.Table == "" {
			result.Table = actual.Table
			result.Key = actual.Key()
		}
	}
	return result
}

func insertAction(resource AuthoritativeResource, after ProjectionRecord) RepairAction {
	return RepairAction{
		Type: RepairInsert, Kind: resource.Kind, UID: resource.UID,
		ResourceNamespace:         resource.Namespace,
		ResourceCreationTimestamp: resource.CreationTimestamp,
		ExpectedResourceVersion:   resource.ResourceVersion, After: &after,
	}
}

func updateAction(resource AuthoritativeResource, before, after ProjectionRecord) RepairAction {
	return RepairAction{
		Type: RepairUpdate, Kind: resource.Kind, UID: resource.UID,
		ResourceNamespace:         resource.Namespace,
		ResourceCreationTimestamp: resource.CreationTimestamp,
		ExpectedResourceVersion:   resource.ResourceVersion, Before: &before, After: &after,
	}
}

func deleteAction(resource AuthoritativeResource, exists bool, before ProjectionRecord) RepairAction {
	action := RepairAction{
		Type: RepairDelete, Kind: resource.Kind, UID: resource.UID,
		ResourceNamespace: resource.Namespace, ResourceCreationTimestamp: resource.CreationTimestamp, Before: &before,
	}
	if exists {
		action.ExpectedResourceVersion = resource.ResourceVersion
	} else {
		action.RequireAbsentResource = true
	}
	return action
}

func firstProjection(projections []ProjectionRecord) ProjectionRecord {
	if len(projections) == 0 {
		return ProjectionRecord{}
	}
	return projections[0]
}

func actionOrder(action RepairActionType) int {
	switch action {
	case RepairDelete:
		return 0
	case RepairUpdate:
		return 1
	default:
		return 2
	}
}

func actionTable(action RepairAction) string {
	if action.After != nil {
		return action.After.Table
	}
	if action.Before != nil {
		return action.Before.Table
	}
	return ""
}

func actionKey(action RepairAction) string {
	if action.After != nil {
		return action.After.Key()
	}
	if action.Before != nil {
		return action.Before.Key()
	}
	return ""
}

func projectionDeleteRepairable(table string) bool {
	switch table {
	case "namespaces_by_name",
		"namespace_mappings",
		"namespace_mappings_by_repository",
		"products_by_identity",
		"products_by_uid",
		productsByNamespaceShard,
		"category_taxonomies_by_name",
		"category_taxonomies_by_uid",
		"collections_by_name",
		"collections_by_uid",
		"product_variants_by_name",
		"product_variants_by_uid",
		"product_variants_by_sku":
		return false
	default:
		return true
	}
}

func categoryTaxonomyLocatorRequiresMaintenance(table string) bool {
	return table == "category_taxonomies_by_name" || table == "category_taxonomies_by_uid"
}

type scyllaProjectionRepairStore struct {
	session  gocqlx.Session
	raw      *gocql.Session
	keyspace string
}

func (s *scyllaProjectionRepairStore) Close() {
	s.raw.Close()
}

const productVariantUnownedIdentityCondition = " AND namespace_uid=null AND initial_name=null AND initial_operation_id=null AND initial_write_fence=null"

type auditRow struct {
	InitialNamespaceUID            *gocql.UUID `db:"namespace_uid"`
	InitialName                    *string     `db:"initial_name"`
	InitialOperationID             *string     `db:"initial_operation_id"`
	InitialWriteFence              *string     `db:"initial_write_fence"`
	TranslationRetired             *bool       `db:"translation_retired"`
	TranslationSourceIdentity      *string     `db:"translation_source_identity"`
	TranslationCoordinationVersion string      `db:"translation_coordination_version"`
	TranslationProjectionRetired   *bool       `db:"translation_projection_retired"`
	ProductMembershipFence         *string     `db:"product_membership_fence"`
	ProductListingState            *string     `db:"product_projection_state"`
	ProductNameFence               *string     `db:"product_name_fence"`
	ProductUIDFence                *string     `db:"product_uid_fence"`
	EnrollmentComplete             bool        `db:"enrollment_complete"`
	Kind                           string      `db:"kind"`
	UID                            gocql.UUID  `db:"uid"`
	RepositoryID                   gocql.UUID  `db:"repository_id"`
	Namespace                      string      `db:"namespace"`
	Name                           string      `db:"name"`
	ResourceVersion                string      `db:"resource_version"`
	CreationTimestamp              time.Time   `db:"creation_timestamp"`
	Bucket                         string      `db:"bucket"`
	SKU                            string      `db:"sku"`
	ProductRefName                 string      `db:"product_ref_name"`
	Status                         string      `db:"status"`
	Ancestor                       string      `db:"ancestor"`
	Depth                          int8        `db:"depth"`
	Descendant                     string      `db:"descendant"`
	DescendantUID                  gocql.UUID  `db:"descendant_uid"`
	CategoryUID                    string      `db:"category_uid"`
	Shard                          int8        `db:"shard"`
	RepositoryCreationEpoch        *int64      `db:"repository_creation_epoch"`
	PendingRepositoryCreations     *int64      `db:"pending_repository_creations"`
	CatalogOwnerOperation          *string     `db:"owner_operation"`
}

func (s *scyllaProjectionRepairStore) scanProductAuditRows(ctx context.Context) ([]auditRow, error) {
	iter := s.session.Session.Query("SELECT * FROM products_by_key").WithContext(ctx).Iter()
	var rows []auditRow
	for {
		row, ok := scanProductListingSweepRow(iter)
		if !ok {
			break
		}
		if row.markerOnly() {
			continue
		}
		audit := auditRow{
			UID: row.uid, Namespace: row.resource.Namespace, CreationTimestamp: row.resource.CreationTimestamp,
			TranslationRetired: row.translationRetired, TranslationSourceIdentity: row.translationSourceIdentity,
		}
		if row.name != nil {
			audit.Name = *row.name
		}
		if row.version != nil {
			audit.ResourceVersion = *row.version
		}
		if row.status != nil {
			audit.Status = *row.status
		}
		if row.repositoryID != nil {
			audit.RepositoryID = *row.repositoryID
		}
		rows = append(rows, audit)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *scyllaProjectionRepairStore) Snapshot(ctx context.Context) (ProjectionSnapshot, error) {
	var snapshot ProjectionSnapshot
	var retiredTargets []struct {
		Kind    string     `db:"kind"`
		UID     gocql.UUID `db:"uid"`
		Retired *bool      `db:"retired"`
	}
	if err := s.session.Query("SELECT kind,uid,retired FROM translation_target_tombstones_by_uid", nil).
		WithContext(ctx).SelectRelease(&retiredTargets); err != nil {
		return ProjectionSnapshot{}, fmt.Errorf("audit retired target UIDs: %w", err)
	}
	retiredUIDs := make(map[string]bool, len(retiredTargets))
	for _, target := range retiredTargets {
		if authoritativeTable(target.Kind) == "" {
			return ProjectionSnapshot{}, fmt.Errorf("%w: invalid retired target kind %q", datastore.ErrRepairRequired, target.Kind)
		}
		retired := target.Retired == nil || *target.Retired
		if !retired {
			var err error
			retired, err = translationTargetUIDRetired(ctx, s.session.Session, target.Kind, target.UID)
			if err != nil {
				return ProjectionSnapshot{}, err
			}
		}
		if retired {
			retiredUIDs[resourceKey(target.Kind, target.UID.String())] = true
		}
	}
	snapshot.retiredTargets = retiredUIDs
	authoritative := []struct {
		kind      string
		table     string
		extraCols string
	}{
		{"ServiceAccount", "service_accounts_by_cluster_name", "enrollment_complete,"},
		{"Namespace", "namespaces_by_uid", "repository_creation_epoch,pending_repository_creations,"},
		{"Repository", "repositories_by_uid", "namespace,"},
		{"Product", "products_by_key", "namespace,status,repository_id,translation_retired,translation_source_identity,"},
		{"CategoryTaxonomy", "category_taxonomies_by_namespace", "namespace,status,repository_id,translation_retired,"},
		{"Collection", "collections_by_namespace", "namespace,repository_id,translation_retired,"},
		{"ProductVariant", "product_variants_by_namespace", "namespace,sku,product_ref_name,repository_id,translation_retired,"},
		{"File", "files_by_namespace", "namespace,repository_id,translation_retired,"},
	}
	for _, source := range authoritative {
		statement := fmt.Sprintf(
			"SELECT %s uid,name,resource_version,creation_timestamp FROM %s",
			source.extraCols, source.table,
		)
		var rows []auditRow
		var err error
		if source.kind == "Product" {
			rows, err = s.scanProductAuditRows(ctx)
		} else {
			rows, err = s.scanAuditRows(ctx, statement)
		}
		if err != nil {
			return ProjectionSnapshot{}, fmt.Errorf("audit authoritative table %s: %w", source.table, err)
		}
		for _, row := range rows {
			if row.TranslationRetired != nil {
				if source.kind == "Product" && *row.TranslationRetired && row.TranslationSourceIdentity == nil {
					sentinel, err := readProductProjectionRetirement(ctx, s.session.Session, row.Namespace, row.CreationTimestamp, row.UID)
					if err != nil {
						return ProjectionSnapshot{}, err
					}
					if !sentinel {
						return ProjectionSnapshot{}, datastore.ErrRepairRequired
					}
					retiredUIDs[resourceKey(source.kind, row.UID.String())] = true
					continue
				}
				proven, err := translationTargetPrimaryRetired(ctx, s.session.Session, AuthoritativeResource{
					Kind: source.kind, UID: row.UID.String(), Namespace: row.Namespace, CreationTimestamp: row.CreationTimestamp,
				})
				if err != nil {
					return ProjectionSnapshot{}, err
				}
				if !proven {
					return ProjectionSnapshot{}, datastore.ErrRepairRequired
				}
				retiredUIDs[resourceKey(source.kind, row.UID.String())] = true
			}
		}
		for _, row := range rows {
			if retiredUIDs[resourceKey(source.kind, row.UID.String())] {
				if source.kind == "Product" && row.TranslationRetired != nil && *row.TranslationRetired && row.TranslationSourceIdentity == nil {
					sentinel, err := readProductProjectionRetirement(ctx, s.session.Session, row.Namespace, row.CreationTimestamp, row.UID)
					if err != nil {
						return ProjectionSnapshot{}, err
					}
					if !sentinel {
						return ProjectionSnapshot{}, datastore.ErrRepairRequired
					}
					continue
				}
				snapshot.retiredTargetRows = append(snapshot.retiredTargetRows, AuthoritativeResource{
					Kind: source.kind, UID: row.UID.String(), Namespace: row.Namespace, Name: row.Name,
					CreationTimestamp: row.CreationTimestamp, ResourceVersion: row.ResourceVersion,
				})
				continue
			}
			resource := AuthoritativeResource{
				EnrollmentIncomplete: source.kind == "ServiceAccount" && !row.EnrollmentComplete,
				Kind:                 source.kind, UID: row.UID.String(), Namespace: row.Namespace, Name: row.Name,
				ResourceVersion: row.ResourceVersion, CreationTimestamp: row.CreationTimestamp,
				SKU: row.SKU, ProductRefName: row.ProductRefName,
			}
			if row.RepositoryID != (gocql.UUID{}) {
				resource.RepositoryID = row.RepositoryID.String()
			}
			if source.kind == "CategoryTaxonomy" {
				path, err := datastore.CategoryResolvedPath(row.Status)
				if err != nil {
					return ProjectionSnapshot{}, fmt.Errorf("audit authoritative table %s: category %s/%s: %w", source.table, row.Namespace, row.Name, err)
				}
				resource.ResolvedPath = path
			}
			if source.kind == "Product" && row.Status != "" {
				var status catalog.ProductStatus
				if err := json.Unmarshal([]byte(row.Status), &status); err != nil {
					return ProjectionSnapshot{}, fmt.Errorf("audit Product %s/%s status: %w", row.Namespace, row.Name, err)
				}
				if status.Resolved != nil && status.Resolved.Category != nil {
					resource.ResolvedPath = append([]string(nil), status.Resolved.Category.Path...)
					if len(resource.ResolvedPath) == 0 {
						resource.ResolvedPath = []string{status.Resolved.Category.Name}
					}
				}
			}
			snapshot.Authoritative = append(snapshot.Authoritative, resource)
			if source.kind == "Namespace" && row.PendingRepositoryCreations != nil && *row.PendingRepositoryCreations > 0 {
				if row.RepositoryCreationEpoch == nil {
					return ProjectionSnapshot{}, fmt.Errorf(
						"scan %s: namespace %s has pending repository creations without an epoch",
						source.table,
						row.UID,
					)
				}
				snapshot.NamespaceRepositoryFences = append(snapshot.NamespaceRepositoryFences, NamespaceRepositoryFenceRepair{
					Namespace:                  row.Name,
					UID:                        row.UID.String(),
					RepositoryCreationEpoch:    *row.RepositoryCreationEpoch,
					PendingRepositoryCreations: *row.PendingRepositoryCreations,
				})
			}
		}
	}
	catalogFences, err := s.scanAuditRows(ctx,
		"SELECT uid,epoch AS repository_creation_epoch,pending AS pending_repository_creations,owner_operation FROM "+namespaceCatalogFencesTable)
	if err != nil {
		return ProjectionSnapshot{}, fmt.Errorf("audit namespace catalog fences: %w", err)
	}
	namespaces := make(map[string]string)
	for _, resource := range snapshot.Authoritative {
		if resource.Kind == "Namespace" {
			namespaces[resource.UID] = resource.Name
		}
	}
	for _, row := range catalogFences {
		if row.PendingRepositoryCreations == nil || row.RepositoryCreationEpoch == nil {
			return ProjectionSnapshot{}, fmt.Errorf("audit namespace catalog fence %s: uninitialized state", row.UID)
		}
		if *row.RepositoryCreationEpoch < 0 || *row.PendingRepositoryCreations < 0 || *row.PendingRepositoryCreations > 1 {
			return ProjectionSnapshot{}, fmt.Errorf("audit namespace catalog fence %s: invalid state", row.UID)
		}
		if row.CatalogOwnerOperation != nil || *row.PendingRepositoryCreations == 0 {
			continue
		}
		name := namespaces[row.UID.String()]
		if name == "" {
			name = row.UID.String()
		}
		snapshot.NamespaceRepositoryFences = append(snapshot.NamespaceRepositoryFences, NamespaceRepositoryFenceRepair{
			Namespace: name, UID: row.UID.String(), Catalog: true,
			RepositoryCreationEpoch: *row.RepositoryCreationEpoch, PendingRepositoryCreations: *row.PendingRepositoryCreations,
		})
	}
	categories := make(map[string]string)
	for _, resource := range snapshot.Authoritative {
		if resource.Kind == "CategoryTaxonomy" {
			categories[resource.Namespace+"\x00"+resource.Name] = resource.UID
		}
	}
	for i := range snapshot.Authoritative {
		resource := &snapshot.Authoritative[i]
		if resource.Kind != "Product" || len(resource.ResolvedPath) == 0 {
			continue
		}
		for _, name := range resource.ResolvedPath {
			if uid, ok := categories[resource.Namespace+"\x00"+name]; ok && uid != "" {
				resource.CategoryUIDs = append(resource.CategoryUIDs, uid)
			}
		}
	}

	projections := []struct {
		table   string
		columns string
		uid     func(auditRow) gocql.UUID
	}{
		{repositoryResourcesTable, "repository_id,shard,kind,uid,namespace,name,creation_timestamp,translation_coordination_version,translation_projection_retired,product_membership_fence", rowUID},
		{"files_by_name", "namespace,name,uid,creation_timestamp", rowUID},
		{"service_accounts_by_cluster_uid", "uid,name,creation_timestamp", rowUID},
		{"service_accounts_by_cluster_bucket", "bucket,uid,name,creation_timestamp", rowUID},
		{"files_by_uid", "uid,namespace,creation_timestamp", rowUID},
		{"namespaces_by_name", "name,uid", rowUID},
		{"namespaces_by_bucket", "bucket,creation_timestamp,uid", rowUID},
		{"repositories_by_namespace", "namespace,bucket,creation_timestamp,uid", rowUID},
		{"repositories_by_bucket", "bucket,creation_timestamp,uid", rowUID},
		{"namespace_mappings", "namespace,name,repository_id", rowRepositoryID},
		{"namespace_mappings_by_repository", "repository_id,namespace,name", rowRepositoryID},
		{"products_by_identity", "namespace,name,uid,creation_timestamp,product_name_fence", rowUID},
		{"products_by_uid", "uid,namespace,creation_timestamp,product_uid_fence", rowUID},
		{productsByNamespaceShard, "namespace,shard,creation_timestamp,uid,product_projection_state", rowUID},
		{"category_taxonomies_by_name", "namespace,name,uid,creation_timestamp", rowUID},
		{"category_taxonomies_by_uid", "uid,namespace,creation_timestamp", rowUID},
		{"collections_by_name", "namespace,name,uid,creation_timestamp", rowUID},
		{"collections_by_uid", "uid,namespace,creation_timestamp", rowUID},
		{"product_variants_by_name", "namespace,name,uid,creation_timestamp", rowUID},
		{"product_variants_by_uid", "uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence", rowUID},
		{"product_variants_by_sku", "namespace,sku,uid,creation_timestamp", rowUID},
		{"product_variants_by_product_ref", "namespace,product_ref_name,creation_timestamp,uid", rowUID},
		{"category_ancestor_index", "namespace,ancestor,depth,descendant,descendant_uid,resource_version", func(row auditRow) gocql.UUID { return row.DescendantUID }},
	}
	for _, source := range projections {
		rows, err := s.scanAuditRows(ctx, "SELECT "+source.columns+" FROM "+source.table)
		if err != nil {
			return ProjectionSnapshot{}, fmt.Errorf("audit projection table %s: %w", source.table, err)
		}
		type nativeMembershipKey struct {
			repository, uid gocql.UUID
			shard           int8
		}
		nativeMemberships := make(map[nativeMembershipKey]struct{})
		if source.table == repositoryResourcesTable {
			for _, row := range rows {
				if row.Kind != "" || row.Name == "" {
					continue
				}
				if _, _, err := decodeProductVariantRepositoryFence(row.Name); err != nil || row.Namespace == "" {
					return ProjectionSnapshot{}, datastore.ErrRepairRequired
				}
				nativeMemberships[nativeMembershipKey{row.RepositoryID, row.UID, row.Shard}] = struct{}{}
			}
		}
		for _, row := range rows {
			if source.table == "products_by_uid" && row.ProductUIDFence != nil {
				fence, err := decodeProductNameFence(*row.ProductUIDFence)
				if err != nil {
					return ProjectionSnapshot{}, err
				}
				if fence.State == "VACANT" || fence.State == productListingReserved || fence.State == productListingRetired {
					continue
				}
			}
			if source.table == "products_by_identity" && row.ProductNameFence != nil {
				fence, err := decodeProductNameFence(*row.ProductNameFence)
				if err != nil {
					return ProjectionSnapshot{}, err
				}
				if fence.State == "VACANT" || fence.State == productListingReserved || fence.State == productListingRetired {
					continue
				}
			}
			if source.table == productsByNamespaceShard && row.ProductListingState != nil {
				if *row.ProductListingState == productListingReserved || *row.ProductListingState == productListingRetired {
					continue
				}
				if *row.ProductListingState != productListingLive {
					return ProjectionSnapshot{}, datastore.ErrRepairRequired
				}
			}
			if source.table == "product_variants_by_uid" && (row.InitialNamespaceUID != nil || row.InitialName != nil ||
				row.InitialOperationID != nil || row.InitialWriteFence != nil) {
				continue
			}
			if source.table == repositoryResourcesTable {
				_, native := nativeMemberships[nativeMembershipKey{row.RepositoryID, row.UID, row.Shard}]
				if native && row.Kind == "ProductVariant" {
					continue
				}
				if row.Kind == "" && row.ProductMembershipFence != nil {
					if _, err := decodeProductRepositoryFence(*row.ProductMembershipFence); err != nil {
						return ProjectionSnapshot{}, err
					}
					continue
				}
				if row.Kind == "" && row.TranslationCoordinationVersion != "" {
					if _, err := datastore.AdvanceTranslationIndexVersion(row.TranslationCoordinationVersion); err != nil || row.TranslationProjectionRetired == nil {
						return ProjectionSnapshot{}, datastore.ErrRepairRequired
					}
					continue
				}
				if row.Kind == "" && native {
					continue
				}
				if row.Kind == "Translation" {
					// Translation owns source-coordinated repair; generic writes
					// cannot safely bypass its retained retry fences.
					continue
				}
			}
			uid := source.uid(row)
			record := ProjectionRecord{
				Table: source.table, UID: uid.String(), Namespace: row.Namespace, Name: row.Name,
				Bucket: row.Bucket, CreationTimestamp: row.CreationTimestamp,
				SKU: row.SKU, ProductRefName: row.ProductRefName,
			}
			if row.RepositoryID != (gocql.UUID{}) {
				record.RepositoryID = row.RepositoryID.String()
			}
			if source.table == repositoryResourcesTable {
				record.Kind, record.Shard = row.Kind, row.Shard
			}
			if source.table == productsByNamespaceShard {
				record.Shard = row.Shard
			}
			if source.table == "category_ancestor_index" {
				record.Name = row.Descendant
				record.Ancestor, record.Depth, record.ResourceVersion = row.Ancestor, int(row.Depth), row.ResourceVersion
			}
			if source.table == "category_products_by_category" || source.table == "category_products_by_product" {
				record.CategoryUID, record.Shard = row.CategoryUID, row.Shard
			}
			snapshot.Projections = append(snapshot.Projections, record)
		}
	}
	return snapshot, nil
}

func (s *scyllaProjectionRepairStore) scanAuditRows(ctx context.Context, statement string) ([]auditRow, error) {
	iter := s.session.Query(statement, nil).WithContext(ctx).PageSize(1000).Iter()
	rows := make([]auditRow, 0, 1000)
	var row auditRow
	for iter.StructScan(&row) {
		if strings.Contains(statement, "service_accounts_by_cluster_") && len(rows) >= 10000 {
			_ = iter.Close()
			return nil, errors.New("ServiceAccount audit exceeds the bounded 10000-row snapshot limit")
		}
		rows = append(rows, row)
		row = auditRow{}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return rows, nil
}

func rowUID(row auditRow) gocql.UUID {
	return row.UID
}

func rowRepositoryID(row auditRow) gocql.UUID {
	return row.RepositoryID
}

func (s *scyllaProjectionRepairStore) LookupResource(ctx context.Context, action RepairAction) (*AuthoritativeResource, error) {
	if action.RequireRetiredTargetUID {
		retired, err := translationTargetUIDRetired(ctx, s.session.Session, action.Kind, mustRepairUUID(action.UID))
		if err != nil {
			return nil, err
		}
		if !retired {
			return nil, fmt.Errorf("%w: target UID retirement proof is missing", datastore.ErrRepairRequired)
		}
		return nil, nil
	}
	if action.Kind == "Product" && actionTable(action) == repositoryResourcesTable {
		return s.lookupProductRepositoryAuthority(ctx, action.UID)
	}
	var rows []auditRow
	var statement string
	var args []any
	switch action.Kind {
	case "ServiceAccount":
		projection := action.After
		if projection == nil {
			projection = action.Before
		}
		if projection == nil || projection.Name == "" {
			return nil, errors.New("ServiceAccount repair requires global name")
		}
		statement, args = "SELECT uid,name,resource_version,creation_timestamp FROM service_accounts_by_cluster_name WHERE name=?", []any{projection.Name}
	case "Namespace":
		statement, args = "SELECT uid,name,resource_version,creation_timestamp FROM namespaces_by_uid WHERE uid=?", []any{mustRepairUUID(action.UID)}
	case "Repository":
		statement, args = "SELECT uid,namespace,name,resource_version,creation_timestamp FROM repositories_by_uid WHERE uid=?", []any{mustRepairUUID(action.UID)}
	case "Product":
		namespace, created := actionNamespace(action), action.ResourceCreationTimestamp
		if created.IsZero() {
			projection := action.After
			if projection == nil {
				projection = action.Before
			}
			if projection != nil {
				created = projection.CreationTimestamp
			}
		}
		if namespace == "" || created.IsZero() {
			var locator productUIDRow
			err := s.session.Query("SELECT uid,namespace,creation_timestamp,product_uid_fence FROM products_by_uid WHERE uid=?", nil).
				WithContext(ctx).Bind(mustRepairUUID(action.UID)).GetRelease(&locator)
			if errors.Is(err, gocql.ErrNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, fmt.Errorf("locate Product repair authority: %w", err)
			}
			if locator.Fence != nil {
				fence, err := decodeProductNameFence(*locator.Fence)
				if err != nil {
					return nil, err
				}
				if fence.State != "LEGACY" && fence.State != productListingLive {
					return nil, datastore.ErrProjectionNotReady
				}
			}
			namespace, created = locator.Namespace, locator.CreationTimestamp
		}
		statement, args = "SELECT uid,namespace,name,resource_version,creation_timestamp FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
			[]any{namespace, created, mustRepairUUID(action.UID)}
	default:
		table := authoritativeTable(action.Kind)
		namespace := actionNamespace(action)
		if table == "" || namespace == "" {
			return nil, fmt.Errorf("cannot locate authoritative %s/%s", action.Kind, action.UID)
		}
		extras := ""
		if action.Kind == "ProductVariant" {
			extras = ",sku,product_ref_name"
		}
		if action.Kind == "CategoryTaxonomy" {
			extras = ",status"
		}
		statement = "SELECT uid,namespace,name,resource_version,creation_timestamp" + extras + " FROM " + table + " WHERE namespace=?"
		args = []any{namespace}
	}
	query := s.session.Query(statement, nil).WithContext(ctx).Bind(args...)
	if action.Kind == "Product" {
		query = query.Consistency(gocql.Serial)
	}
	if err := query.SelectRelease(&rows); err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.UID.String() == action.UID {
			if authoritativeTable(action.Kind) != "" {
				primaryRetired, err := translationTargetPrimaryRetired(ctx, s.session.Session, AuthoritativeResource{
					Kind: action.Kind, UID: action.UID, Namespace: row.Namespace, CreationTimestamp: row.CreationTimestamp,
				})
				if err != nil {
					return nil, err
				}
				if primaryRetired {
					return nil, nil
				}
				retired, err := translationTargetUIDRetired(ctx, s.session.Session, action.Kind, row.UID)
				if err != nil {
					return nil, err
				}
				if retired {
					return nil, nil
				}
			}
			resource := &AuthoritativeResource{
				Kind: action.Kind, UID: action.UID, Namespace: row.Namespace, Name: row.Name,
				ResourceVersion: row.ResourceVersion, CreationTimestamp: row.CreationTimestamp,
				SKU: row.SKU, ProductRefName: row.ProductRefName,
			}
			if action.Kind == "CategoryTaxonomy" {
				path, err := datastore.CategoryResolvedPath(row.Status)
				if err != nil {
					return nil, fmt.Errorf("category %s/%s status: %w", row.Namespace, row.Name, err)
				}
				resource.ResolvedPath = path
			}
			return resource, nil
		}
	}
	return nil, nil
}

func authoritativeTable(kind string) string {
	switch kind {
	case "Product":
		return "products_by_key"
	case "CategoryTaxonomy":
		return "category_taxonomies_by_namespace"
	case "Collection":
		return "collections_by_namespace"
	case "ProductVariant":
		return "product_variants_by_namespace"
	case "File":
		return "files_by_namespace"
	default:
		return ""
	}
}

func actionNamespace(action RepairAction) string {
	if action.ResourceNamespace != "" {
		return action.ResourceNamespace
	}
	if action.After != nil && action.After.Namespace != "" {
		return action.After.Namespace
	}
	if action.Before != nil {
		return action.Before.Namespace
	}
	return ""
}

func mustRepairUUID(value string) gocql.UUID {
	uid, _ := gocql.ParseUUID(value)
	return uid
}

func (s *scyllaProjectionRepairStore) ApplyAction(ctx context.Context, action RepairAction) (applied bool, retErr error) {
	if action.Kind == "Product" && actionTable(action) == repositoryResourcesTable {
		return s.repairProductRepository(ctx, action)
	}
	if (action.Before != nil && action.Before.Table == "products_by_identity") ||
		(action.After != nil && action.After.Table == "products_by_identity") {
		return false, fmt.Errorf("%w: Product name maintenance requires a sink fence", datastore.ErrRepairRequired)
	}
	if (action.Before != nil && action.Before.Table == "products_by_uid") ||
		(action.After != nil && action.After.Table == "products_by_uid") {
		return false, fmt.Errorf("%w: Product UID maintenance requires a sink fence", datastore.ErrRepairRequired)
	}
	if (action.Before != nil && action.Before.Table == categoryAncestorIndexTable) ||
		(action.After != nil && action.After.Table == categoryAncestorIndexTable) {
		return false, fmt.Errorf("%w: category ancestor projection mutation requires a cross-table mutation fence", datastore.ErrRepairRequired)
	}
	switch action.Type {
	case RepairInsert:
		if action.After.Table == productsByNamespaceShard {
			resource := AuthoritativeResource{Kind: action.Kind, UID: action.UID, Namespace: action.ResourceNamespace,
				Name: action.After.Name, CreationTimestamp: action.ResourceCreationTimestamp, ResourceVersion: action.ExpectedResourceVersion}
			expected := productListingProjection(resource)
			if !action.After.Equal(expected) {
				return false, fmt.Errorf("%w: Product listing action does not match authority identity", datastore.ErrRepairRequired)
			}
			return s.RepairMissingProductListing(ctx, resource)
		}
		return s.insertProjection(ctx, *action.After)
	case RepairUpdate:
		if action.Before.Table == productsByNamespaceShard {
			return false, fmt.Errorf("%w: Product listing updates are not safe", datastore.ErrRepairRequired)
		}
		return s.updateProjection(ctx, *action.Before, *action.After)
	case RepairDelete:
		if action.Before.Table == productsByNamespaceShard {
			return false, fmt.Errorf("%w: Product listing deletes are not safe", datastore.ErrRepairRequired)
		}
		resource, err := s.LookupResource(ctx, action)
		if err != nil {
			return false, err
		}
		if !repairDeleteResourceMatches(action, resource) {
			return false, nil
		}
		return s.deleteProjection(ctx, *action.Before)
	default:
		return false, fmt.Errorf("unsupported repair action %q", action.Type)
	}
}

func (s *scyllaProjectionRepairStore) CompleteRepositoryRepairs(
	ctx context.Context,
	fences []NamespaceRepositoryFenceRepair,
) error {
	store := &scyllaDatastore{
		session:                s.session,
		namespaceByUIDTable:    NamespaceByUID,
		namespaceByNameTable:   NamespaceByName,
		namespaceByBucketTable: NamespaceByBucket,
	}
	for _, fence := range fences {
		if err := store.completeNamespaceRepositoryRepair(ctx, fence); err != nil {
			return fmt.Errorf("namespace %s: %w", fence.Namespace, err)
		}
	}
	return nil
}

func (s *scyllaProjectionRepairStore) MarkCategoryProductProjectionReady(ctx context.Context) error {
	return s.session.Query("INSERT INTO category_product_projection_state (projection,ready) VALUES (?,?)", nil).WithContext(ctx).Bind("category-products", true).ExecRelease()
}

// Repair runs under the existing operator-enforced writer maintenance window.
// Readiness is published only after the full projection verification succeeds.
func (s *scyllaProjectionRepairStore) MarkRepositoryCatalogProjectionReady(ctx context.Context) error {
	iter := s.session.Query("SELECT uid FROM repositories_by_uid", nil).WithContext(ctx).PageSize(100).Iter()
	var row struct {
		UID gocql.UUID `db:"uid"`
	}
	for iter.StructScan(&row) {
		if err := s.session.Query("INSERT INTO repository_catalog_projection_state (repository_id,membership_ready) VALUES (?,?)", nil).
			WithContext(ctx).Bind(row.UID, true).ExecRelease(); err != nil {
			_ = iter.Close()
			return err
		}
	}
	return iter.Close()
}

func repairDeleteResourceMatches(action RepairAction, resource *AuthoritativeResource) bool {
	if action.RequireAbsentResource {
		return resource == nil
	}
	return resource != nil &&
		action.ExpectedResourceVersion != "" &&
		resource.ResourceVersion == action.ExpectedResourceVersion
}

func (s *scyllaProjectionRepairStore) insertProjection(ctx context.Context, row ProjectionRecord) (bool, error) {
	uid := mustRepairUUID(row.UID)
	if row.Table == repositoryResourcesTable {
		statement, args := guardLegacyProductVariantRepositoryWrite(row,
			"INSERT INTO "+row.Table+" (repository_id,shard,kind,uid,namespace,name,creation_timestamp) VALUES (?,?,?,?,?,?,?) IF NOT EXISTS",
			[]any{mustRepairUUID(row.RepositoryID), row.Shard, row.Kind, uid, row.Namespace, row.Name, row.CreationTimestamp})
		statement, args = guardLegacyProductRepositoryWrite(row, statement, args)
		return s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecCASRelease()
	}
	var statement string
	var args []any
	switch row.Table {
	case "service_accounts_by_cluster_uid":
		statement, args = "INSERT INTO service_accounts_by_cluster_uid (uid,name,creation_timestamp) VALUES (?,?,?) IF NOT EXISTS", []any{uid, row.Name, row.CreationTimestamp}
	case "service_accounts_by_cluster_bucket":
		statement, args = "INSERT INTO service_accounts_by_cluster_bucket (bucket,creation_timestamp,uid,name) VALUES (?,?,?,?) IF NOT EXISTS", []any{row.Bucket, row.CreationTimestamp, uid, row.Name}
	case "namespaces_by_name":
		statement, args = "INSERT INTO namespaces_by_name (name,uid) VALUES (?,?) IF NOT EXISTS", []any{row.Name, uid}
	case "namespaces_by_bucket":
		statement, args = "INSERT INTO namespaces_by_bucket (bucket,creation_timestamp,uid) VALUES (?,?,?) IF NOT EXISTS", []any{row.Bucket, row.CreationTimestamp, uid}
	case "repositories_by_namespace":
		statement, args = "INSERT INTO repositories_by_namespace (namespace,bucket,creation_timestamp,uid) VALUES (?,?,?,?) IF NOT EXISTS", []any{row.Namespace, row.Bucket, row.CreationTimestamp, uid}
	case "repositories_by_bucket":
		statement, args = "INSERT INTO repositories_by_bucket (bucket,creation_timestamp,uid) VALUES (?,?,?) IF NOT EXISTS", []any{row.Bucket, row.CreationTimestamp, uid}
	case productsByNamespaceShard:
		statement, args = "INSERT INTO "+productsByNamespaceShard+" (namespace,shard,creation_timestamp,uid) VALUES (?,?,?,?) IF NOT EXISTS", []any{row.Namespace, row.Shard, row.CreationTimestamp, uid}
	case "namespace_mappings":
		statement, args = "INSERT INTO namespace_mappings (namespace,name,repository_id) VALUES (?,?,?) IF NOT EXISTS", []any{row.Namespace, row.Name, uid}
	case "namespace_mappings_by_repository":
		statement, args = "INSERT INTO namespace_mappings_by_repository (repository_id,namespace,name) VALUES (?,?,?) IF NOT EXISTS", []any{uid, row.Namespace, row.Name}
	case "products_by_identity", "category_taxonomies_by_name", "collections_by_name", "product_variants_by_name", "files_by_name":
		statement, args = fmt.Sprintf("INSERT INTO %s (namespace,name,uid,creation_timestamp) VALUES (?,?,?,?) IF NOT EXISTS", row.Table), []any{row.Namespace, row.Name, uid, row.CreationTimestamp}
	case "products_by_uid", "category_taxonomies_by_uid", "collections_by_uid", "product_variants_by_uid", "files_by_uid":
		statement, args = fmt.Sprintf("INSERT INTO %s (uid,namespace,creation_timestamp) VALUES (?,?,?) IF NOT EXISTS", row.Table), []any{uid, row.Namespace, row.CreationTimestamp}
	case "product_variants_by_sku":
		statement, args = "INSERT INTO product_variants_by_sku (namespace,sku,uid,creation_timestamp) VALUES (?,?,?,?) IF NOT EXISTS", []any{row.Namespace, row.SKU, uid, row.CreationTimestamp}
	case "product_variants_by_product_ref":
		statement, args = "INSERT INTO product_variants_by_product_ref (namespace,product_ref_name,creation_timestamp,uid) VALUES (?,?,?,?) IF NOT EXISTS", []any{row.Namespace, row.ProductRefName, row.CreationTimestamp, uid}
	case "category_ancestor_index":
		// A row-local IF NOT EXISTS cannot fence a concurrent authority change.
		return false, fmt.Errorf("%w: category ancestor insertion requires a cross-table mutation fence", datastore.ErrRepairRequired)
	case "category_products_by_category", "category_products_by_product":
		return false, fmt.Errorf("%w: obsolete category membership tables are not active projections", datastore.ErrRepairRequired)
	default:
		return false, fmt.Errorf("unsupported projection table %q", row.Table)
	}
	return s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecCASRelease()
}

func (s *scyllaProjectionRepairStore) updateProjection(ctx context.Context, before, after ProjectionRecord) (bool, error) {
	uid := mustRepairUUID(after.UID)
	if after.Table == repositoryResourcesTable {
		statement, args := guardLegacyProductVariantRepositoryWrite(after,
			"UPDATE "+after.Table+" SET namespace=?,name=?,creation_timestamp=? WHERE repository_id=? AND shard=? AND kind=? AND uid=? IF namespace=? AND name=? AND creation_timestamp=?",
			[]any{after.Namespace, after.Name, after.CreationTimestamp, mustRepairUUID(after.RepositoryID), after.Shard, after.Kind, uid, before.Namespace, before.Name, before.CreationTimestamp})
		statement, args = guardLegacyProductRepositoryWrite(after, statement, args)
		return s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecCASRelease()
	}
	var statement string
	var args []any
	switch after.Table {
	case "service_accounts_by_cluster_uid":
		statement, args = "UPDATE service_accounts_by_cluster_uid SET name=?,creation_timestamp=? WHERE uid=? IF name=? AND creation_timestamp=?", []any{after.Name, after.CreationTimestamp, uid, before.Name, before.CreationTimestamp}
	case "service_accounts_by_cluster_bucket":
		statement, args = "UPDATE service_accounts_by_cluster_bucket SET name=? WHERE bucket=? AND creation_timestamp=? AND uid=? IF name=?", []any{after.Name, before.Bucket, before.CreationTimestamp, uid, before.Name}
	case "namespaces_by_name":
		statement, args = "UPDATE namespaces_by_name SET uid=? WHERE name=? IF uid=?", []any{uid, after.Name, mustRepairUUID(before.UID)}
	case "namespace_mappings":
		statement, args = "UPDATE namespace_mappings SET repository_id=? WHERE namespace=? AND name=? IF repository_id=?", []any{uid, after.Namespace, after.Name, mustRepairUUID(before.UID)}
	case "namespace_mappings_by_repository":
		statement, args = "UPDATE namespace_mappings_by_repository SET namespace=?,name=? WHERE repository_id=? IF namespace=? AND name=?", []any{after.Namespace, after.Name, uid, before.Namespace, before.Name}
	case "products_by_identity", "category_taxonomies_by_name", "collections_by_name", "product_variants_by_name", "files_by_name":
		statement = fmt.Sprintf("UPDATE %s SET uid=?,creation_timestamp=? WHERE namespace=? AND name=? IF uid=? AND creation_timestamp=?", after.Table)
		args = []any{uid, after.CreationTimestamp, after.Namespace, after.Name, mustRepairUUID(before.UID), before.CreationTimestamp}
	case "products_by_uid", "category_taxonomies_by_uid", "collections_by_uid", "product_variants_by_uid", "files_by_uid":
		statement = fmt.Sprintf("UPDATE %s SET namespace=?,creation_timestamp=? WHERE uid=? IF namespace=? AND creation_timestamp=?", after.Table)
		args = []any{after.Namespace, after.CreationTimestamp, uid, before.Namespace, before.CreationTimestamp}
	case "product_variants_by_sku":
		statement = "UPDATE product_variants_by_sku SET uid=?,creation_timestamp=? WHERE namespace=? AND sku=? IF uid=? AND creation_timestamp=?"
		args = []any{uid, after.CreationTimestamp, after.Namespace, after.SKU, mustRepairUUID(before.UID), before.CreationTimestamp}
	default:
		return false, fmt.Errorf("projection %s cannot be updated in place", after.Table)
	}
	if after.Table == "product_variants_by_uid" {
		statement += productVariantUnownedIdentityCondition
	}
	return s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecCASRelease()
}

func (s *scyllaProjectionRepairStore) deleteProjection(ctx context.Context, row ProjectionRecord) (bool, error) {
	if row.Table == repositoryResourcesTable {
		statement, args := guardLegacyProductVariantRepositoryWrite(row,
			"DELETE FROM "+row.Table+" WHERE repository_id=? AND shard=? AND kind=? AND uid=? IF EXISTS",
			[]any{mustRepairUUID(row.RepositoryID), row.Shard, row.Kind, mustRepairUUID(row.UID)})
		statement, args = guardLegacyProductRepositoryWrite(row, statement, args)
		return s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecCASRelease()
	}
	uid := mustRepairUUID(row.UID)
	var statement string
	var args []any
	switch row.Table {
	case "service_accounts_by_cluster_uid":
		statement, args = "DELETE FROM service_accounts_by_cluster_uid WHERE uid=? IF name=? AND creation_timestamp=?", []any{uid, row.Name, row.CreationTimestamp}
	case "service_accounts_by_cluster_bucket":
		statement, args = "DELETE FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=? IF name=?", []any{row.Bucket, row.CreationTimestamp, uid, row.Name}
	case "namespaces_by_name":
		statement, args = "DELETE FROM namespaces_by_name WHERE name=? IF uid=?", []any{row.Name, uid}
	case "namespaces_by_bucket":
		statement, args = "DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=? IF EXISTS", []any{row.Bucket, row.CreationTimestamp, uid}
	case "repositories_by_namespace":
		statement, args = "DELETE FROM repositories_by_namespace WHERE namespace=? AND bucket=? AND creation_timestamp=? AND uid=? IF EXISTS", []any{row.Namespace, row.Bucket, row.CreationTimestamp, uid}
	case "repositories_by_bucket":
		statement, args = "DELETE FROM repositories_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=? IF EXISTS", []any{row.Bucket, row.CreationTimestamp, uid}
	case productsByNamespaceShard:
		statement, args = "DELETE FROM "+productsByNamespaceShard+" WHERE namespace=? AND shard=? AND creation_timestamp=? AND uid=? IF EXISTS", []any{row.Namespace, row.Shard, row.CreationTimestamp, uid}
	case "namespace_mappings":
		statement, args = "DELETE FROM namespace_mappings WHERE namespace=? AND name=? IF repository_id=?", []any{row.Namespace, row.Name, uid}
	case "namespace_mappings_by_repository":
		statement, args = "DELETE FROM namespace_mappings_by_repository WHERE repository_id=? IF namespace=? AND name=?", []any{uid, row.Namespace, row.Name}
	case "products_by_identity", "category_taxonomies_by_name", "collections_by_name", "product_variants_by_name", "files_by_name":
		statement, args = fmt.Sprintf("DELETE FROM %s WHERE namespace=? AND name=? IF uid=?", row.Table), []any{row.Namespace, row.Name, uid}
	case "products_by_uid", "category_taxonomies_by_uid", "collections_by_uid", "product_variants_by_uid", "files_by_uid":
		statement, args = fmt.Sprintf("DELETE FROM %s WHERE uid=? IF namespace=? AND creation_timestamp=?", row.Table), []any{uid, row.Namespace, row.CreationTimestamp}
	case "product_variants_by_sku":
		statement, args = "DELETE FROM product_variants_by_sku WHERE namespace=? AND sku=? IF uid=?", []any{row.Namespace, row.SKU, uid}
	case "product_variants_by_product_ref":
		statement, args = "DELETE FROM product_variants_by_product_ref WHERE namespace=? AND product_ref_name=? AND creation_timestamp=? AND uid=? IF EXISTS", []any{row.Namespace, row.ProductRefName, row.CreationTimestamp, uid}
	case "category_ancestor_index":
		statement, args = "DELETE FROM category_ancestor_index WHERE namespace=? AND ancestor=? AND depth=? AND descendant=? IF descendant_uid=? AND resource_version=?", []any{row.Namespace, row.Ancestor, int8(row.Depth), row.Name, uid, row.ResourceVersion}
	case "category_products_by_category", "category_products_by_product":
		return false, fmt.Errorf("%w: obsolete category membership tables are not active projections", datastore.ErrRepairRequired)
	default:
		return false, fmt.Errorf("unsupported projection table %q", row.Table)
	}
	if row.Table == "product_variants_by_uid" {
		statement += productVariantUnownedIdentityCondition
	}
	return s.session.Query(statement, nil).WithContext(ctx).Bind(args...).ExecCASRelease()
}

func (s *scyllaProjectionRepairStore) CompleteServiceAccountEnrollments(ctx context.Context, accounts []AuthoritativeResource) error {
	store := &scyllaDatastore{session: s.session, serviceAccountByNameTable: ServiceAccountByName, serviceAccountByUIDTable: ServiceAccountByUID}
	for _, account := range accounts {
		row, err := store.serviceAccountAuthority(ctx, account.Name)
		if err != nil {
			return err
		}
		if row.UID.String() != account.UID || row.ResourceVersion != account.ResourceVersion || !row.CreationTimestamp.Equal(account.CreationTimestamp) {
			return datastore.ErrConflict
		}
		reservation, err := store.serviceAccountUIDReservation(ctx, row.UID)
		if err != nil {
			return err
		}
		if reservation.Name != row.Name || !reservation.CreationTimestamp.Equal(row.CreationTimestamp) {
			return datastore.ErrConflict
		}
		if err := store.insertServiceAccountListingProjection(ctx, row); err != nil {
			return err
		}
		if err := store.completeServiceAccountEnrollment(ctx, row); err != nil {
			return err
		}
	}
	return nil
}
