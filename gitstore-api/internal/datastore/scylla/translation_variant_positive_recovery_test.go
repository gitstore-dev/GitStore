// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTranslationVariantPositiveLaneRetainsCandidateAcrossFailures(t *testing.T) {
	for _, failure := range []string{"scan", "save-before", "save-after", "repair", "repair-save-after", "cancellation"} {
		t.Run(failure, func(t *testing.T) {
			var stored *string
			candidate := productVariantProjectionCandidate{
				Namespace: "shop", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), UID: uuid.NewString(),
			}
			injected := errors.New("injected")
			fail, scans, repairs := true, 0, 0
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			io := translationVariantPositiveRecoveryIO{
				read: func(context.Context, string) (*string, error) { return stored, nil },
				save: func(_ context.Context, _ string, previous *string, raw string) error {
					require.Equal(t, stored, previous)
					if fail && failure == "save-before" {
						return injected
					}
					stored = &raw
					if fail && (failure == "save-after" || failure == "repair-save-after" && repairs > 0) {
						return injected
					}
					return nil
				},
				page: func(_ context.Context, shard int, cursor []byte) (*productVariantProjectionCandidate, []byte, error) {
					scans++
					require.Equal(t, 4, shard)
					require.Empty(t, cursor)
					if fail && failure == "scan" {
						return &candidate, []byte{9}, injected
					}
					if fail && failure == "cancellation" {
						cancel()
					}
					return &candidate, []byte{9}, nil
				},
				repair: func(_ context.Context, found productVariantProjectionCandidate) error {
					repairs++
					require.Equal(t, candidate, found)
					if fail && failure == "repair" {
						return datastore.ErrRepairRequired
					}
					return nil
				},
			}
			err := advanceTranslationVariantPositiveLane(ctx, "owned", 4, io)
			if failure == "repair" || failure == "repair-save-after" {
				require.NoError(t, err)
				err = advanceTranslationVariantPositiveLane(ctx, "owned", 4, io)
			}
			require.Error(t, err)
			if failure == "scan" || failure == "save-before" || failure == "cancellation" {
				require.Nil(t, stored, "failed discovery must not advance the page")
			} else {
				checkpoint, err := decodeTranslationVariantPositiveCheckpoint(*stored, "owned", 4, false)
				require.NoError(t, err)
				require.Equal(t, []byte{9}, checkpoint.Cursor)
				if failure == "repair-save-after" {
					require.Nil(t, checkpoint.Pending, "ack loss after completed repair is safe")
					return
				}
				require.Equal(t, candidate, *checkpoint.Pending, "unresolved work must remain durable")
			}
			fail = false
			require.NoError(t, advanceTranslationVariantPositiveLane(t.Context(), "owned", 4, io))
			if repairs == 0 {
				require.NoError(t, advanceTranslationVariantPositiveLane(t.Context(), "owned", 4, io))
			}
			checkpoint, err := decodeTranslationVariantPositiveCheckpoint(*stored, "owned", 4, false)
			require.NoError(t, err)
			require.Nil(t, checkpoint.Pending)
			require.Equal(t, []byte{9}, checkpoint.Cursor)
			require.LessOrEqual(t, scans, 2)
		})
	}
}

func TestTranslationVariantPositiveLaneRejectsUntrustedCheckpoint(t *testing.T) {
	for _, invalid := range []string{"keyspace", "shard", "cursor", "identity", "unknown-field", "anchor-pending"} {
		t.Run(invalid, func(t *testing.T) {
			checkpoint := translationVariantPositiveCheckpoint{
				Version: 1, Keyspace: "owned", Shard: 4,
				Pending: &productVariantProjectionCandidate{
					Namespace: "shop", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), UID: uuid.NewString(),
				},
			}
			switch invalid {
			case "keyspace":
				checkpoint.Keyspace = "foreign"
			case "shard":
				checkpoint.Shard = 5
			case "cursor":
				checkpoint.Cursor = make([]byte, 16385)
			case "identity":
				checkpoint.Pending.CreationTimestamp = time.Time{}
			}
			raw, err := json.Marshal(checkpoint)
			require.NoError(t, err)
			if invalid == "unknown-field" {
				raw = append(raw[:len(raw)-1], []byte(`,"Coverage":"Verified"}`)...)
			}
			_, err = decodeTranslationVariantPositiveCheckpoint(string(raw), "owned", 4, invalid == "anchor-pending")
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
}

func TestTranslationVariantPositiveBlockedLaneDoesNotStarveHealthyLaneAfterRestart(t *testing.T) {
	for _, permanent := range []error{datastore.ErrRepairRequired, datastore.ErrConflict} {
		t.Run(permanent.Error(), func(t *testing.T) {
			persisted := make(map[string]string)
			candidate := func(name string) productVariantProjectionCandidate {
				return productVariantProjectionCandidate{
					Namespace: name, CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), UID: uuid.NewString(),
				}
			}
			blocked, healthy := candidate("blocked"), candidate("healthy")
			var blockedAttempts, healthyRepairs int
			scans := make(map[int]int)
			restart := func() translationVariantPositiveRecoveryIO {
				return translationVariantPositiveRecoveryIO{
					read: func(_ context.Context, scope string) (*string, error) {
						raw, exists := persisted[scope]
						if !exists {
							return nil, nil
						}
						return &raw, nil
					},
					save: func(_ context.Context, scope string, previous *string, raw string) error {
						current, exists := persisted[scope]
						if exists != (previous != nil) || exists && current != *previous {
							return datastore.ErrConflict
						}
						persisted[scope] = raw
						return nil
					},
					page: func(_ context.Context, shard int, cursor []byte) (*productVariantProjectionCandidate, []byte, error) {
						scans[shard]++
						require.Empty(t, cursor)
						switch shard {
						case 0:
							return &blocked, []byte{7}, nil
						case 1:
							return &healthy, []byte{8}, nil
						default:
							return nil, nil, nil
						}
					},
					repair: func(_ context.Context, found productVariantProjectionCandidate) error {
						switch found {
						case blocked:
							blockedAttempts++
							return permanent
						case healthy:
							healthyRepairs++
							return nil
						default:
							t.Fatal("unexpected candidate")
							return nil
						}
					},
				}
			}
			io := restart()
			for turn := 0; turn < 64; turn++ {
				require.NoError(t, maintainTranslationVariantPositiveRecovery(t.Context(), "owned", io))
			}
			blockedScope, healthyScope := translationVariantPositiveScope+"/00", translationVariantPositiveScope+"/01"
			retained := persisted[blockedScope]
			assertBlocked := func(err error) {
				require.ErrorIs(t, err, permanent)
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "blocked conflicts must not be suppressed as benign contention")
				require.Contains(t, err.Error(), "lane="+blockedScope)
				require.Contains(t, err.Error(), "namespace="+blocked.Namespace)
				require.Contains(t, err.Error(), "uid="+blocked.UID)
				require.Equal(t, retained, persisted[blockedScope], "neither candidate nor its continuation may be discarded")
				anchor, err := decodeTranslationVariantPositiveCheckpoint(persisted[translationVariantPositiveScope], "owned", 0, true)
				require.NoError(t, err)
				require.Equal(t, 1, anchor.Shard, "the persisted anchor must rotate despite permanent failure")
			}
			assertBlocked(maintainTranslationVariantPositiveRecovery(t.Context(), "owned", io))
			io = restart()
			require.NoError(t, maintainTranslationVariantPositiveRecovery(t.Context(), "owned", io))
			repaired, err := decodeTranslationVariantPositiveCheckpoint(persisted[healthyScope], "owned", 1, false)
			require.NoError(t, err)
			require.Nil(t, repaired.Pending)
			require.Equal(t, []byte{8}, repaired.Cursor)
			require.Equal(t, 1, healthyRepairs)
			for turn := 2; turn < 64; turn++ {
				require.NoError(t, maintainTranslationVariantPositiveRecovery(t.Context(), "owned", io))
			}
			assertBlocked(maintainTranslationVariantPositiveRecovery(t.Context(), "owned", restart()))
			require.Equal(t, 2, blockedAttempts, "permanent failure must be retried after restart, not interpreted as absence")
			require.Equal(t, 1, scans[0])
			require.Equal(t, 1, scans[1])
		})
	}
}

func positiveVariantFixture(t *testing.T) (*productVariantSourceRow, *datastore.TranslationTargetFence) {
	t.Helper()
	row := variantSourceRowFixture(t)
	live := false
	row.TranslationRetired = &live
	row.WriteFence = optionalRelationText(uuid.NewString())
	digest, err := translation.TargetContentDigestStringSpec(t.Context(), row.APIVersion, row.Kind, row.Spec, row.Body)
	require.NoError(t, err)
	token := uuid.NewString()
	identity, err := json.Marshal(datastore.TranslationTargetSourceIdentity{
		NamespaceUID: row.NamespaceUID.String(), WriteToken: token, ContentDigest: digest,
	})
	require.NoError(t, err)
	row.TranslationSourceIdentity = string(identity)
	head := &datastore.TranslationTargetFence{
		Target: datastore.TranslationTargetKey{
			NamespaceUID: row.NamespaceUID.String(), APIVersion: row.APIVersion, Kind: row.Kind, Name: row.Name,
		},
		Token: token, Phase: datastore.TranslationTargetStable, CreationTimestamp: row.CreationTimestamp,
		Evidence: &catalog.TranslationTargetEvidence{
			Namespace: row.Namespace, UID: row.UID.String(), Name: row.Name, APIVersion: row.APIVersion, Kind: row.Kind,
			Generation: row.Generation, ResourceVersion: row.ResourceVersion, Revision: row.Revision, ContentDigest: digest,
		},
	}
	return &row, head
}

func TestTranslationVariantPositiveRecoveryRequiresCurrentMaterialAndHead(t *testing.T) {
	for _, change := range []string{
		"none", "missing-authority", "missing-head", "empty-head", "stale-head", "body", "spec",
		"namespace", "token", "canceled", "unfenced", "unknown-retirement", "retired", "deleting", "busy", "pending",
	} {
		t.Run(change, func(t *testing.T) {
			row, head := positiveVariantFixture(t)
			switch change {
			case "missing-authority":
				row = nil
			case "missing-head":
				head = nil
			case "empty-head":
				head.Evidence = nil
			case "stale-head":
				head.Evidence.ResourceVersion = "6"
			case "body":
				row.Body += " changed"
			case "spec":
				row.Spec = "{"
			case "namespace":
				head.Target.NamespaceUID = uuid.NewString()
			case "token":
				head.Token = uuid.NewString()
			case "canceled":
				row.TranslationSourceIdentity = row.TranslationSourceIdentity[:len(row.TranslationSourceIdentity)-1] + `,"Canceled":true}`
			case "unfenced":
				row.WriteFence = nil
			case "unknown-retirement":
				row.TranslationRetired = nil
			case "retired":
				*row.TranslationRetired = true
			case "deleting":
				row.DeletionTimestamp = &row.CreationTimestamp
			case "busy":
				row.MutationIntent = optionalRelationText("{}")
			case "pending":
				row.PendingBucket = optionalRelationText("pending")
			}

			source, err := translationVariantPositiveSource(t.Context(), row, head)
			if change == "none" {
				require.NoError(t, err)
				require.Equal(t, row.UID.String(), source.UID)
			} else {
				require.Error(t, err)
				require.Nil(t, source)
			}
		})
	}
}

func TestTranslationVariantPositiveRecoveryRepairsOnlyVerifiedDerivedDrift(t *testing.T) {
	for _, change := range []string{"missing", "stale", "missing-authority", "missing-head", "uid", "claims", "source-race", "head-race"} {
		t.Run(change, func(t *testing.T) {
			row, head := positiveVariantFixture(t)
			original := *row
			if change == "stale" {
				row.NamespaceBucket = optionalRelationText("wrong-bucket")
			}
			candidate := productVariantProjectionCandidate{Namespace: row.Namespace, CreationTimestamp: row.CreationTimestamp, UID: row.UID.String()}
			writes, reads := 0, 0
			claims := &productVariantProjectionSourceClaims{}
			io := translationVariantPositiveCandidateIO{
				authority: func(context.Context, string, time.Time, string) (*productVariantSourceRow, error) {
					reads++
					if change == "missing-authority" {
						return nil, datastore.ErrNotFound
					}
					image := *row
					if change == "source-race" && reads > 1 {
						image.ResourceVersion = "8"
					}
					return &image, nil
				},
				head: func(context.Context, datastore.TranslationTargetKey) (*datastore.TranslationTargetFence, error) {
					if change == "missing-head" {
						return nil, datastore.ErrNotFound
					}
					image := datastore.CloneTranslationTargetFence(head)
					if change == "head-race" && reads > 1 {
						image.Token = uuid.NewString()
					}
					return image, nil
				},
				uid: func(_ context.Context, _ *productVariantSourceRow, retired, _ bool) error {
					require.False(t, retired)
					if change == "uid" {
						return datastore.ErrRepairRequired
					}
					return nil
				},
				claims: func(_ context.Context, _ *productVariantSourceRow, _ string, retired, _ bool) (*productVariantProjectionSourceClaims, string, error) {
					require.False(t, retired)
					if change == "claims" {
						return nil, "CLAIM_MISSING", nil
					}
					return claims, "MATCH", nil
				},
				repair: func(_ context.Context, observed *productVariantSourceRow, _ *datastore.ProductVariant, discovery productVariantSourceDiscovery, guard func() error) error {
					if err := guard(); err != nil {
						return err
					}
					require.True(t, reflect.DeepEqual(row, observed))
					require.Nil(t, discovery.Pending, "positive repair cannot open lifecycle work")
					row.NamespaceBucket, row.GlobalBucket = discovery.Namespace, discovery.Global
					row.ParentNameBucket, row.ParentUIDBucket = discovery.ParentName, discovery.ParentUID
					writes++
					return nil
				},
			}
			err := repairTranslationVariantPositiveCandidate(t.Context(), candidate, io)
			if change == "missing" || change == "stale" {
				require.NoError(t, err)
				require.Equal(t, 1, writes)
				require.NoError(t, repairTranslationVariantPositiveCandidate(t.Context(), candidate, io))
				require.Equal(t, 1, writes, "a converged row must not be rewritten")
				require.NotNil(t, row.NamespaceBucket)
				require.NotNil(t, row.GlobalBucket)
				require.NotNil(t, row.ParentNameBucket)
				image := *row
				image.NamespaceBucket, image.GlobalBucket, image.ParentNameBucket, image.ParentUIDBucket = nil, nil, nil, nil
				require.Equal(t, original, image, "accepted source, claims and lifecycle fields must remain untouched")
			} else {
				require.Error(t, err)
				require.Zero(t, writes)
				if change == "missing-authority" || change == "missing-head" {
					require.ErrorIs(t, err, datastore.ErrRepairRequired, "missing authority or head cannot establish vacancy")
				}
			}
		})
	}
}
