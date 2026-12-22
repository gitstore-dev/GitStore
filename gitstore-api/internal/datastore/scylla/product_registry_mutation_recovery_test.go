// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func productRegistryMutationRecoveryFixture(t *testing.T, operation string) (
	*productRegistryModel, productRegistrySnapshot, productMutationIntent, productMutationPayload, *productRegistryImportedAuthority,
) {
	t.Helper()
	registry := &productRegistryModel{
		fence:   productRegistryFence{1, gocql.UUID{}, productRegistryActive},
		entries: map[productRegistryKey]productRegistryEntry{},
	}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, "11111111-1111-4111-8111-111111111111"))
	key, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	snapshot, err := readProductRegistrySnapshot(t.Context(), store, key)
	require.NoError(t, err)
	intent := productMutationIntent{
		Operation: operation, OperationID: "22222222-2222-4222-8222-222222222222",
		NamespaceUID: image.NamespaceUID, ProductUID: image.UID,
		CreationTimestamp: image.CreationTimestamp, ExpectedResourceVersion: image.ResourceVersion,
	}
	payload := productMutationPayload{Previous: &image.productRow}
	var next *productRegistryImportedAuthority
	if operation != "delete" {
		updated := image
		updated.ResourceVersion, updated.Body, updated.MutationOperationID = "2", "updated", intent.OperationID
		intent.TargetResourceVersion = updated.ResourceVersion
		payload.Next = &updated.productRow
		next = &updated
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	intent.Payload = string(raw)
	payload, err = decodeProductIntentPayload(intent)
	require.NoError(t, err)
	return registry, snapshot, intent, payload, next
}

func productRegistryBackfillFixture(t *testing.T) (*productRegistryModel, productMutationIntent, productMutationPayload) {
	t.Helper()
	registry := &productRegistryModel{
		fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{},
	}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	image.NamespaceState, image.FenceGeneration = "ACTIVE", 1
	image.APIVersion, image.Kind, image.Generation = "catalog.gitstore.dev/v1beta1", "Product", 1
	image.Spec, image.Body = `{"name":"product"}`, "body"
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, uuid.NewString()))
	operation := uuid.NewString()
	next, grant, err := planProductTranslationBackfill(t.Context(), &image.productRow, operation, nil)
	require.NoError(t, err)
	payload := productMutationPayload{Previous: &image.productRow, Next: next, BackfillGrant: grant}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	intent := productMutationIntent{
		Operation: "translation-backfill", OperationID: operation, NamespaceUID: image.NamespaceUID,
		ProductUID: image.UID, ProductShard: image.Shard, CreationTimestamp: image.CreationTimestamp,
		ExpectedResourceVersion: image.ResourceVersion, TargetResourceVersion: image.ResourceVersion, Payload: string(raw),
	}
	payload, err = decodeProductIntentPayload(intent)
	require.NoError(t, err)
	return registry, intent, payload
}

func TestProductRegistryCommittedMutationRecoveryDuringImport(t *testing.T) {
	for _, operation := range []string{"update", "delete"} {
		t.Run(operation, func(t *testing.T) {
			registry, before, intent, payload, after := productRegistryMutationRecoveryFixture(t, operation)
			writer := &productRegistryAuthorityModel{registry: registry}
			require.NoError(t, mutateProductRegistryAuthority(t.Context(), writer, intent.ProductUID, before, after, intent.ExpectedResourceVersion, intent.OperationID))
			registry.fence = productRegistryFence{2, registryTestUUIDValue, productRegistryRecovering}
			restarted := &productRegistryAuthorityModel{registry: registry}
			decision, err := resolveProductRegistryMutation(t.Context(), restarted, intent, payload)
			require.NoError(t, err)
			require.True(t, decision.Committed)
			require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), writer, intent.ProductUID, before, after, intent.ExpectedResourceVersion, intent.OperationID), datastore.ErrConflict)
			registry.fence = productRegistryFence{3, gocql.UUID{}, productRegistryCleaning}
			decision, err = resolveProductRegistryMutation(t.Context(), restarted, intent, payload)
			require.NoError(t, err)
			require.True(t, decision.Committed)
			registry.fence.Owner = registryTestUUIDValue
			_, err = resolveProductRegistryMutation(t.Context(), restarted, intent, payload)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		})
	}
}

func TestProductRegistryCommittedMutationRacesCleanup(t *testing.T) {
	registry, before, intent, payload, after := productRegistryMutationRecoveryFixture(t, "update")
	writer := &productRegistryAuthorityModel{registry: registry}
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), writer, intent.ProductUID, before, after, intent.ExpectedResourceVersion, intent.OperationID))
	recovery := &productRegistryAuthorityModel{registry: registry}
	waiting, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	recovery.afterRead = func(key productRegistryKey) {
		if key == (productRegistryKey{productRegistryProgress, "mutation/" + intent.OperationID}) {
			once.Do(func() { close(waiting); <-release })
		}
	}
	result := make(chan error, 1)
	go func() {
		decision, err := resolveProductRegistryMutation(t.Context(), recovery, intent, payload)
		if err == nil && !decision.Committed {
			err = datastore.ErrConflict
		}
		result <- err
	}()
	<-waiting
	registry.mu.Lock()
	registry.fence = productRegistryFence{2, gocql.UUID{}, productRegistryCleaning}
	registry.mu.Unlock()
	close(release)
	require.NoError(t, <-result)
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), writer, intent.ProductUID, before, after, intent.ExpectedResourceVersion, intent.OperationID), datastore.ErrConflict)
}

func TestProductRegistryBackfillCommitAndAbortAfterRestart(t *testing.T) {
	for _, commitFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "abort-first", true: "commit-first"}[commitFirst], func(t *testing.T) {
			registry, intent, payload := productRegistryBackfillFixture(t)
			writer := &productRegistryAuthorityModel{registry: registry, loseAck: true, loseReads: true}
			if commitFirst {
				require.Error(t, commitProductRegistryMutation(t.Context(), writer, intent, payload.Next))
			}
			restarted := &productRegistryAuthorityModel{registry: registry}
			decision, err := resolveProductRegistryMutation(t.Context(), restarted, intent, payload)
			require.NoError(t, err)
			require.Equal(t, commitFirst, decision.Committed)
			err = commitProductRegistryMutation(t.Context(), restarted, intent, payload.Next)
			if commitFirst {
				require.NoError(t, err)
				require.Equal(t, payload.Next.TranslationSourceIdentity, decision.After.TranslationSourceIdentity)
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
			key, err := productRegistryUIDKey(intent.ProductUID)
			require.NoError(t, err)
			snapshot, err := readProductRegistrySnapshot(t.Context(), restarted, key)
			require.NoError(t, err)
			want := payload.Previous.TranslationSourceIdentity
			if commitFirst {
				want = payload.Next.TranslationSourceIdentity
			}
			require.Equal(t, want, snapshot.image.TranslationSourceIdentity)
		})
	}
}

func TestProductRegistryBackfillFencesStaleDeleteAtSameVersion(t *testing.T) {
	registry, intent, payload := productRegistryBackfillFixture(t)
	store := &productRegistryAuthorityModel{registry: registry}
	key, err := productRegistryUIDKey(intent.ProductUID)
	require.NoError(t, err)
	before, err := readProductRegistrySnapshot(t.Context(), store, key)
	require.NoError(t, err)
	require.NoError(t, commitProductRegistryMutation(t.Context(), store, intent, payload.Next))
	err = mutateProductRegistryAuthority(t.Context(), store, intent.ProductUID, before, nil,
		intent.ExpectedResourceVersion, uuid.NewString())
	require.ErrorIs(t, err, datastore.ErrConflict)
	after, err := readProductRegistrySnapshot(t.Context(), store, key)
	require.NoError(t, err)
	require.Equal(t, payload.Next.TranslationSourceIdentity, after.image.TranslationSourceIdentity)
}

func TestProductRegistryMutationRecoveryAbortWinsAndSurvivesRestart(t *testing.T) {
	for _, operation := range []string{"update", "update-status", "delete"} {
		t.Run(operation, func(t *testing.T) {
			registry, snapshot, intent, payload, next := productRegistryMutationRecoveryFixture(t, operation)
			recovery := &productRegistryAuthorityModel{registry: registry, loseAck: true, loseReads: true}
			_, err := resolveProductRegistryMutation(t.Context(), recovery, intent, payload)
			require.Error(t, err)
			restarted := &productRegistryAuthorityModel{registry: registry}
			decision, err := resolveProductRegistryMutation(t.Context(), restarted, intent, payload)
			require.NoError(t, err)
			require.False(t, decision.Committed)
			require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), restarted, intent.ProductUID,
				snapshot, next, intent.ExpectedResourceVersion, intent.OperationID), datastore.ErrConflict)
			uid, err := productRegistryUIDKey(intent.ProductUID)
			require.NoError(t, err)
			current, err := readProductRegistrySnapshot(t.Context(), restarted, uid)
			require.NoError(t, err)
			require.Equal(t, snapshot.image, current.image)
		})
	}
}

func TestProductRegistryMutationRecoveryCommitWinsAfterLostAcknowledgement(t *testing.T) {
	for _, operation := range []string{"update", "update-status", "delete"} {
		t.Run(operation, func(t *testing.T) {
			registry, snapshot, intent, payload, next := productRegistryMutationRecoveryFixture(t, operation)
			writer := &productRegistryAuthorityModel{registry: registry, loseAck: true, loseReads: true}
			require.Error(t, mutateProductRegistryAuthority(t.Context(), writer, intent.ProductUID,
				snapshot, next, intent.ExpectedResourceVersion, intent.OperationID))
			restarted := &productRegistryAuthorityModel{registry: registry}
			decision, err := resolveProductRegistryMutation(t.Context(), restarted, intent, payload)
			require.NoError(t, err)
			require.True(t, decision.Committed)
			require.Equal(t, snapshot.image.productRow, *decision.Before)
			if next == nil {
				require.Nil(t, decision.After)
			} else {
				require.Equal(t, next.productRow, *decision.After)
			}
			require.NoError(t, mutateProductRegistryAuthority(t.Context(), restarted, intent.ProductUID,
				productRegistrySnapshot{}, next, intent.ExpectedResourceVersion, intent.OperationID))
		})
	}
}

func TestProductRegistryMutationRecoveryRacesCommit(t *testing.T) {
	for _, operation := range []string{"update", "delete"} {
		t.Run(operation, func(t *testing.T) {
			registry, snapshot, intent, payload, next := productRegistryMutationRecoveryFixture(t, operation)
			writer := &productRegistryAuthorityModel{registry: registry}
			recovery := &productRegistryAuthorityModel{registry: registry}
			key := productRegistryKey{productRegistryProgress, "mutation/" + intent.OperationID}
			var once sync.Once
			recovery.afterRead = func(read productRegistryKey) {
				if read == key {
					once.Do(func() {
						require.NoError(t, mutateProductRegistryAuthority(t.Context(), writer, intent.ProductUID,
							snapshot, next, intent.ExpectedResourceVersion, intent.OperationID))
					})
				}
			}
			decision, err := resolveProductRegistryMutation(t.Context(), recovery, intent, payload)
			require.NoError(t, err)
			require.True(t, decision.Committed)
		})
	}
}

func TestCommitProductRegistryMutationRetriesAfterRestart(t *testing.T) {
	for _, operation := range []string{"update", "update-status", "delete"} {
		t.Run(operation, func(t *testing.T) {
			registry, _, intent, payload, _ := productRegistryMutationRecoveryFixture(t, operation)
			writer := &productRegistryAuthorityModel{registry: registry, loseAck: true, loseReads: true}
			require.Error(t, commitProductRegistryMutation(t.Context(), writer, intent, payload.Next))
			restarted := &productRegistryAuthorityModel{registry: registry}
			require.NoError(t, commitProductRegistryMutation(t.Context(), restarted, intent, payload.Next))
			decision, err := resolveProductRegistryMutation(t.Context(), restarted, intent, payload)
			require.NoError(t, err)
			require.True(t, decision.Committed)
		})
	}
}

func TestCommitProductRegistryMutationRejectsStalePreimage(t *testing.T) {
	registry, snapshot, intent, payload, _ := productRegistryMutationRecoveryFixture(t, "update")
	store := &productRegistryAuthorityModel{registry: registry}
	competing := snapshot.image
	competing.ResourceVersion, competing.Body = "2", "winner"
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), store, intent.ProductUID, snapshot,
		&competing, intent.ExpectedResourceVersion, "33333333-3333-4333-8333-333333333333"))
	require.ErrorIs(t, commitProductRegistryMutation(t.Context(), store, intent, payload.Next), datastore.ErrConflict)
	decision, err := resolveProductRegistryMutation(t.Context(), store, intent, payload)
	require.NoError(t, err)
	require.False(t, decision.Committed)
}

func TestCommitProductRegistryMutationRacesAbort(t *testing.T) {
	for _, operation := range []string{"update", "delete"} {
		t.Run(operation, func(t *testing.T) {
			registry, _, intent, payload, _ := productRegistryMutationRecoveryFixture(t, operation)
			writer := &productRegistryAuthorityModel{registry: registry}
			recovery := &productRegistryAuthorityModel{registry: registry}
			key := productRegistryKey{productRegistryProgress, "mutation/" + intent.OperationID}
			var once sync.Once
			writer.afterRead = func(read productRegistryKey) {
				if read == key {
					once.Do(func() {
						decision, err := resolveProductRegistryMutation(t.Context(), recovery, intent, payload)
						require.NoError(t, err)
						require.False(t, decision.Committed)
					})
				}
			}
			require.ErrorIs(t, commitProductRegistryMutation(t.Context(), writer, intent, payload.Next), datastore.ErrConflict)
			decision, err := resolveProductRegistryMutation(t.Context(), recovery, intent, payload)
			require.NoError(t, err)
			require.False(t, decision.Committed)
		})
	}
}

func TestProductRegistryMutationRecoveryRejectsChangedImages(t *testing.T) {
	registry, snapshot, intent, payload, next := productRegistryMutationRecoveryFixture(t, "update")
	store := &productRegistryAuthorityModel{registry: registry}
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), store, intent.ProductUID,
		snapshot, next, intent.ExpectedResourceVersion, intent.OperationID))
	key := productRegistryKey{productRegistryProgress, "mutation/" + intent.OperationID}
	original := registry.entries[key]
	for _, mutate := range []func(*productRegistryMutationRecord){
		func(record *productRegistryMutationRecord) { record.Before.Body = "different" },
		func(record *productRegistryMutationRecord) { record.After.Body = "different" },
		func(record *productRegistryMutationRecord) { record.Kind = "delete" },
	} {
		var record productRegistryMutationRecord
		require.NoError(t, json.Unmarshal(original.Payload, &record))
		mutate(&record)
		raw, err := json.Marshal(record)
		require.NoError(t, err)
		changed := original
		changed.Payload = raw
		registry.entries[key] = changed
		_, err = resolveProductRegistryMutation(t.Context(), store, intent, payload)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}

func TestProductRegistryEmptyMapsSurviveRecoveryAndNextMutation(t *testing.T) {
	for _, field := range []string{"labels", "annotations"} {
		t.Run(field, func(t *testing.T) {
			registry, snapshot, intent, payload, _ := productRegistryMutationRecoveryFixture(t, "update")
			setEmpty := func(row *productRow) {
				if field == "labels" {
					row.Labels = map[string]string{}
				} else {
					row.Annotations = map[string]string{}
				}
			}
			setEmpty(payload.Previous)
			setEmpty(payload.Next)
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			intent.Payload = string(raw)
			payload, err = decodeProductIntentPayload(intent)
			require.NoError(t, err)
			store := &productRegistryAuthorityModel{registry: registry}
			require.NoError(t, commitProductRegistryMutation(t.Context(), store, intent, payload.Next))

			eventKey := productRegistryKey{productRegistryProgress, "mutation/" + intent.OperationID}
			event := registry.entries[eventKey]
			var record productRegistryMutationRecord
			require.NoError(t, json.Unmarshal(event.Payload, &record))
			require.Nil(t, record.Before.Labels)
			require.Nil(t, record.Before.Annotations)
			require.Nil(t, record.After.Labels)
			require.Nil(t, record.After.Annotations)
			expectedEvent := productRegistryChange{Entry: event}
			setEmpty(&record.Before.productRow)
			setEmpty(&record.After.productRow)
			event.Payload, err = json.Marshal(record)
			require.NoError(t, err)
			registry.entries[eventKey] = event
			recorded, err := productRegistryMutationRecorded(t.Context(), store, expectedEvent)
			require.NoError(t, err)
			require.True(t, recorded)

			uid, err := productRegistryUIDKey(intent.ProductUID)
			require.NoError(t, err)
			authority, err := readProductRegistrySnapshot(t.Context(), store, uid)
			require.NoError(t, err)
			image := authority.image
			setEmpty(&image.productRow)
			entry := registry.entries[authority.authority.Key]
			entry.Payload, err = json.Marshal(image)
			require.NoError(t, err)
			registry.entries[entry.Key] = entry

			restarted := &productRegistryAuthorityModel{registry: registry}
			decision, err := resolveProductRegistryMutation(t.Context(), restarted, intent, payload)
			require.NoError(t, err)
			require.True(t, decision.Committed)
			shard := *decision.After
			shard.Labels, shard.Annotations = nil, nil
			require.True(t, productRegistryCreateProjectionMatches(decision.After, &shard, intent.OperationID))
			require.True(t, sameProductRecoveryAuthority(decision.After, &shard))
			projection := *decision.After
			projection.Shard, projection.MutationOperationID = 0, ""
			require.True(t, productLegacyProjectionEqual(&projection, &shard))
			different := shard
			if field == "labels" {
				different.Labels = map[string]string{"meaningful": "value"}
			} else {
				different.Annotations = map[string]string{"meaningful": "value"}
			}
			require.False(t, productRegistryCreateProjectionMatches(decision.After, &different, intent.OperationID))
			require.False(t, sameProductRecoveryAuthority(decision.After, &different))
			require.False(t, productLegacyProjectionEqual(&projection, &different))
			require.NoError(t, mutateProductRegistryAuthority(t.Context(), restarted, intent.ProductUID,
				snapshot, &productRegistryImportedAuthority{productRow: shard}, intent.ExpectedResourceVersion, intent.OperationID))

			shard.MutationOperationID = ""
			next := shard
			next.ResourceVersion, next.Body, next.MutationOperationID = "3", "next", "33333333-3333-4333-8333-333333333333"
			setEmpty(&next)
			following := productMutationIntent{
				Operation: "update", OperationID: next.MutationOperationID,
				NamespaceUID: shard.NamespaceUID, ProductUID: shard.UID, CreationTimestamp: shard.CreationTimestamp,
				ExpectedResourceVersion: shard.ResourceVersion, TargetResourceVersion: next.ResourceVersion,
			}
			raw, err = json.Marshal(productMutationPayload{Previous: &shard, Next: &next})
			require.NoError(t, err)
			following.Payload = string(raw)
			require.NoError(t, commitProductRegistryMutation(t.Context(), restarted, following, &next))
			if field == "labels" {
				next.Labels = map[string]string{"meaningful": "value"}
			} else {
				next.Annotations = map[string]string{"meaningful": "value"}
			}
			require.ErrorIs(t, commitProductRegistryMutation(t.Context(), restarted, following, &next), datastore.ErrRepairRequired)
		})
	}
}

func TestProductRegistryMutationRecoveryUsesFrozenTargetToken(t *testing.T) {
	registry, snapshot, intent, payload, _ := productRegistryMutationRecoveryFixture(t, "update")
	previous := &snapshot.image.productRow
	previous.APIVersion, previous.Kind, previous.Generation = "catalog.gitstore.dev/v1beta1", "Product", 1
	previous.Spec = `{"title":"Before"}`
	beforeDigest, err := translation.TargetContentDigestStringSpec(t.Context(), previous.APIVersion, previous.Kind, previous.Spec, previous.Body)
	require.NoError(t, err)
	token := uuid.NewString()
	source := translationTargetSourceRecord{TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
		NamespaceUID: previous.NamespaceUID.String(), WriteToken: token, ContentDigest: beforeDigest,
	}}
	raw, err := json.Marshal(source)
	require.NoError(t, err)
	previous.TranslationSourceIdentity = string(raw)
	next := *previous
	next.ResourceVersion, next.Spec, next.MutationOperationID = "2", `{"title":"After"}`, intent.OperationID
	afterDigest, err := translation.TargetContentDigestStringSpec(t.Context(), next.APIVersion, next.Kind, next.Spec, next.Body)
	require.NoError(t, err)
	source.WriteToken, source.ContentDigest, source.MutationID = "", afterDigest, intent.OperationID
	raw, err = json.Marshal(source)
	require.NoError(t, err)
	next.TranslationSourceIdentity = string(raw)
	target := datastore.TranslationTargetKey{
		NamespaceUID: previous.NamespaceUID.String(), APIVersion: previous.APIVersion, Kind: previous.Kind, Name: previous.Name,
	}
	before := &datastore.TranslationTargetFence{
		Target: target, Token: token, Phase: datastore.TranslationTargetStable, CreationTimestamp: previous.CreationTimestamp,
		Evidence: &catalog.TranslationTargetEvidence{
			APIVersion: previous.APIVersion, Kind: previous.Kind, Namespace: previous.Namespace, Name: previous.Name,
			UID: previous.UID.String(), Generation: previous.Generation, ResourceVersion: previous.ResourceVersion, ContentDigest: beforeDigest,
		},
	}
	proof, err := json.Marshal(translationTargetSourceProof{Namespace: previous.Namespace, PreviousIdentity: &previous.TranslationSourceIdentity})
	require.NoError(t, err)
	write := datastore.TranslationTargetWriteIntent{
		ID: uuid.NewString(), PreviousUID: previous.UID.String(), NextUID: previous.UID.String(),
		ExpectedResourceVersion: previous.ResourceVersion, SourceDigest: afterDigest,
		SourceProof: string(proof), CreationTimestamp: previous.CreationTimestamp,
	}
	future, err := datastore.PlanTranslationTargetWrite(before, target, write, token)
	require.NoError(t, err)
	payload.Previous, payload.Next = previous, &next
	payload.TargetGrant = &productTranslationTargetGrant{Before: before, Intent: write, Future: future, RevocationToken: uuid.NewString()}
	raw, err = json.Marshal(payload)
	require.NoError(t, err)
	intent.Payload = string(raw)
	payload, err = decodeProductIntentPayload(intent)
	require.NoError(t, err)
	require.NoError(t, validateProductTranslationTargetGrantPayload(t.Context(), intent, payload))

	source.WriteToken = future.Token
	raw, err = json.Marshal(source)
	require.NoError(t, err)
	committed := next
	committed.TranslationSourceIdentity = string(raw)
	event, err := productRegistryMutationChange(intent.OperationID, "update", &snapshot.image,
		&productRegistryImportedAuthority{productRow: committed})
	require.NoError(t, err)
	registry.entries[event.Entry.Key] = event.Entry
	store := &productRegistryAuthorityModel{registry: registry}
	decision, err := resolveProductRegistryMutation(t.Context(), store, intent, payload)
	require.NoError(t, err)
	require.Equal(t, committed, *decision.After)

	source.WriteToken = uuid.NewString()
	raw, err = json.Marshal(source)
	require.NoError(t, err)
	committed.TranslationSourceIdentity = string(raw)
	event, err = productRegistryMutationChange(intent.OperationID, "update", &snapshot.image,
		&productRegistryImportedAuthority{productRow: committed})
	require.NoError(t, err)
	registry.entries[event.Entry.Key] = event.Entry
	_, err = resolveProductRegistryMutation(t.Context(), store, intent, payload)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)

	recoveryRegistry := &productRegistryModel{
		fence:   productRegistryFence{1, gocql.UUID{}, productRegistryActive},
		entries: map[productRegistryKey]productRegistryEntry{},
	}
	recovery := &productRegistryAuthorityModel{registry: recoveryRegistry}
	require.NoError(t, createProductRegistryAuthority(t.Context(), recovery, snapshot.image,
		"11111111-1111-4111-8111-111111111111"))
	decision, err = resolveProductRegistryMutation(t.Context(), recovery, intent, payload)
	require.NoError(t, err)
	require.False(t, decision.Committed)
	var canceled translationTargetSourceRecord
	require.NoError(t, json.Unmarshal([]byte(payload.Previous.TranslationSourceIdentity), &canceled))
	canceled.WriteToken, canceled.Canceled, canceled.MutationID = future.Token, true, intent.OperationID
	raw, err = json.Marshal(canceled)
	require.NoError(t, err)
	current := *payload.Previous
	current.MutationOperationID, current.TranslationSourceIdentity = intent.OperationID, string(raw)
	recovery.loseAck = true
	require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), recovery, nil, intent, payload, &current, func() error { return nil }))
	restarted := &productRegistryAuthorityModel{registry: recoveryRegistry}
	require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), restarted, nil, intent, payload, &current, func() error { return nil }))
	uid, err := productRegistryUIDKey(intent.ProductUID)
	require.NoError(t, err)
	settled, err := readProductRegistrySnapshot(t.Context(), restarted, uid)
	require.NoError(t, err)
	require.Equal(t, current.TranslationSourceIdentity, settled.image.TranslationSourceIdentity)
	canceled.WriteToken = uuid.NewString()
	raw, err = json.Marshal(canceled)
	require.NoError(t, err)
	changed := current
	changed.TranslationSourceIdentity = string(raw)
	require.ErrorIs(t, settleAbortedProductRegistryTarget(t.Context(), restarted, nil, intent, payload, &changed, func() error { return nil }), datastore.ErrRepairRequired)
	source.WriteToken = future.Token
	raw, err = json.Marshal(source)
	require.NoError(t, err)
	committed.TranslationSourceIdentity = string(raw)
	require.ErrorIs(t, commitProductRegistryMutation(t.Context(), restarted, intent, &committed), datastore.ErrConflict)

	newCleaningRegistry := func(t *testing.T) (*productRegistryModel, *productRegistryAuthorityModel) {
		t.Helper()
		r := &productRegistryModel{
			fence:   productRegistryFence{1, gocql.UUID{}, productRegistryActive},
			entries: map[productRegistryKey]productRegistryEntry{},
		}
		s := &productRegistryAuthorityModel{registry: r}
		require.NoError(t, createProductRegistryAuthority(t.Context(), s, snapshot.image, uuid.NewString()))
		decision, err := resolveProductRegistryMutation(t.Context(), s, intent, payload)
		require.NoError(t, err)
		require.False(t, decision.Committed)
		r.fence = productRegistryFence{2, gocql.UUID{}, productRegistryCleaning}
		return r, s
	}
	for _, cancellationToken := range []string{future.Token, payload.TargetGrant.RevocationToken} {
		t.Run("cleaning-"+cancellationToken, func(t *testing.T) {
			r, s := newCleaningRegistry(t)
			var canceled translationTargetSourceRecord
			require.NoError(t, json.Unmarshal([]byte(current.TranslationSourceIdentity), &canceled))
			canceled.WriteToken = cancellationToken
			raw, err := json.Marshal(canceled)
			require.NoError(t, err)
			image := current
			image.TranslationSourceIdentity = string(raw)
			s.loseAck = true
			require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), s, nil, intent, payload, &image, func() error { return nil }))
			restarted := &productRegistryAuthorityModel{registry: r}
			require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), restarted, nil, intent, payload, &image, func() error { return nil }))
			_, err = readProductRegistrySnapshot(t.Context(), restarted, uid)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			settled, err := readProductRegistrySnapshotForSettlement(t.Context(), restarted, uid, true)
			require.NoError(t, err)
			require.Equal(t, image.TranslationSourceIdentity, settled.image.TranslationSourceIdentity)
		})
	}
	t.Run("cleanup takeover fences stale settlement", func(t *testing.T) {
		r, stale := newCleaningRegistry(t)
		err := settleAbortedProductRegistryTarget(t.Context(), stale, nil, intent, payload, &current, func() error {
			r.fence = productRegistryFence{3, registryTestUUIDValue, productRegistryRecovering}
			return nil
		})
		require.ErrorIs(t, err, datastore.ErrConflict)
		actual, err := readProductRegistrySnapshotForSettlement(t.Context(), stale, uid, true)
		require.NoError(t, err)
		require.Equal(t, payload.Previous.TranslationSourceIdentity, actual.image.TranslationSourceIdentity)
		require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), stale, nil, intent, payload, &current, func() error { return nil }))
	})
	t.Run("stale worker cannot overwrite successor", func(t *testing.T) {
		r, stale := newCleaningRegistry(t)
		winner := &productRegistryAuthorityModel{registry: r}
		err := settleAbortedProductRegistryTarget(t.Context(), stale, nil, intent, payload, &current, func() error {
			require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), winner, nil, intent, payload, &current, func() error { return nil }))
			r.fence = productRegistryFence{3, gocql.UUID{}, productRegistryActive}
			settled, err := readProductRegistrySnapshot(t.Context(), winner, uid)
			require.NoError(t, err)
			successor := settled.image
			successor.Body, successor.ResourceVersion, successor.MutationOperationID = "successor", "2", uuid.NewString()
			return mutateProductRegistryAuthority(t.Context(), winner, intent.ProductUID, settled, &successor,
				settled.image.ResourceVersion, successor.MutationOperationID)
		})
		require.ErrorIs(t, err, datastore.ErrConflict)
		actual, err := readProductRegistrySnapshot(t.Context(), winner, uid)
		require.NoError(t, err)
		require.Equal(t, "successor", actual.image.Body)
	})

	newRetained := func(t *testing.T, keep ...string) (*productRegistryModel, *productSourceBarrierModel) {
		t.Helper()
		r := &productRegistryModel{
			fence:   productRegistryFence{1, gocql.UUID{}, productRegistryActive},
			entries: map[productRegistryKey]productRegistryEntry{},
		}
		store := &productRegistryAuthorityModel{registry: r}
		require.NoError(t, createProductRegistryAuthority(t.Context(), store, snapshot.image, uuid.NewString()))
		decision, err := resolveProductRegistryMutation(t.Context(), store, intent, payload)
		require.NoError(t, err)
		require.False(t, decision.Committed)
		kept := make(map[string]bool)
		for _, kind := range keep {
			kept[kind] = true
		}
		for key := range r.entries {
			if (key.Kind == productRegistryAuthority || key.Kind == productRegistryName || key.Kind == productRegistryUID) && !kept[key.Kind] {
				delete(r.entries, key)
			}
		}
		r.fence = productRegistryFence{2, registryTestUUIDValue, productRegistryRecovering}
		operation, err := gocql.RandomUUID()
		require.NoError(t, err)
		operation[6] = operation[6]&0x0f | productRegistryRecoveryOperationVersion<<4
		grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1,
			NamespaceUID: registryTestUUIDValue, OperationID: operation.String()}
		barrier := &productSourceBarrierModel{
			fence: r.fence, revision: 1, grant: &grant,
			state: productRegistrySourceBarrier{Namespace: grant.NamespaceUID, Operation: grant.OperationID,
				Grant: &grant, Acquired: true, Staged: productNamespaceShardCount},
		}
		for i := range barrier.staged {
			barrier.staged[i] = true
		}
		return r, barrier
	}
	for _, kinds := range [][]string{nil, {productRegistryAuthority}, {productRegistryName}, {productRegistryUID},
		{productRegistryAuthority, productRegistryName}, {productRegistryAuthority, productRegistryUID}} {
		t.Run("retained-"+fmt.Sprint(kinds), func(t *testing.T) {
			r, barrier := newRetained(t, kinds...)
			store := &productRegistryAuthorityModel{registry: r}
			require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), store, barrier, intent, payload, &current, func() error { return nil }))
			restarted := &productRegistryAuthorityModel{registry: r}
			require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), restarted, barrier, intent, payload, &current, func() error { return nil }))
			authorityKey, err := productRegistryAuthorityKey(intent.NamespaceUID, intent.ProductUID, intent.CreationTimestamp)
			require.NoError(t, err)
			if entry, found := r.entries[authorityKey]; found {
				image, err := productRegistryDecodeAuthority(entry)
				require.NoError(t, err)
				require.Equal(t, current.TranslationSourceIdentity, image.TranslationSourceIdentity)
			}
		})
	}
	t.Run("retained lost acknowledgement and competing recovery", func(t *testing.T) {
		r, barrier := newRetained(t, productRegistryAuthority)
		writer := &productRegistryAuthorityModel{registry: r, loseAck: true}
		err := settleAbortedProductRegistryTarget(t.Context(), writer, barrier, intent, payload, &current, func() error { return nil })
		require.ErrorContains(t, err, "lost acknowledgement")
		restarted := &productRegistryAuthorityModel{registry: r}
		require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), restarted, barrier, intent, payload, &current, func() error { return nil }))
	})
	t.Run("retained concurrent settlers", func(t *testing.T) {
		r, barrier := newRetained(t, productRegistryAuthority)
		delayed := &productRegistryAuthorityModel{registry: r}
		waiting, release := make(chan struct{}), make(chan struct{})
		result := make(chan error, 1)
		go func() {
			result <- settleAbortedProductRegistryTarget(t.Context(), delayed, barrier, intent, payload, &current, func() error {
				close(waiting)
				<-release
				return nil
			})
		}()
		<-waiting
		winner := &productRegistryAuthorityModel{registry: r}
		err := settleAbortedProductRegistryTarget(t.Context(), winner, barrier, intent, payload, &current, func() error { return nil })
		close(release)
		require.NoError(t, err)
		require.ErrorIs(t, <-result, datastore.ErrConflict)
		require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), delayed, barrier, intent, payload, &current, func() error { return nil }))
	})
	t.Run("retained deferred source imports after drain", func(t *testing.T) {
		r, barrier := newRetained(t, productRegistryAuthority)
		store := &productRegistryAuthorityModel{registry: r}
		require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), store, barrier, intent, payload, &current, func() error { return nil }))
		image := snapshot.image
		image.TranslationSourceIdentity = current.TranslationSourceIdentity
		claim := productRegistryClaimFor(image.productRow, uuid.NewString())
		authorityKey, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
		require.NoError(t, err)
		nameKey, err := productRegistryNameKey(image.NamespaceUID, image.Name)
		require.NoError(t, err)
		uidKey, err := productRegistryUIDKey(image.UID)
		require.NoError(t, err)
		authorityRaw, err := json.Marshal(image)
		require.NoError(t, err)
		claimRaw, err := json.Marshal(claim)
		require.NoError(t, err)
		importer := &productImportModel{fence: r.fence, target: map[productRegistryKey]productRegistryImportRecord{},
			sourceRows: [3][]productRegistryImportRecord{
				{{key: authorityKey, payload: authorityRaw}},
				{{key: nameKey, payload: claimRaw}},
				{{key: uidKey, payload: claimRaw}},
			},
		}
		for key, entry := range r.entries {
			if key.Kind == productRegistryAuthority || key.Kind == productRegistryName || key.Kind == productRegistryUID {
				importer.target[key] = productRegistryImportRecord{key: key, payload: entry.Payload, tombstone: entry.Tombstone}
			}
		}
		finishProductImport(t, importer, r.fence)
		imported := importer.target[authorityKey]
		var got productRegistryImportedAuthority
		require.NoError(t, json.Unmarshal(imported.payload, &got))
		require.Equal(t, current.TranslationSourceIdentity, got.TranslationSourceIdentity)
	})
	t.Run("retained stale takeover", func(t *testing.T) {
		r, barrier := newRetained(t, productRegistryAuthority)
		store := &productRegistryAuthorityModel{registry: r}
		err := settleAbortedProductRegistryTarget(t.Context(), store, barrier, intent, payload, &current, func() error {
			r.fence = productRegistryFence{3, gocql.UUID{}, productRegistryCleaning}
			barrier.fence = r.fence
			return nil
		})
		require.ErrorIs(t, err, datastore.ErrConflict)
	})
	t.Run("retained unclosed barrier", func(t *testing.T) {
		r, barrier := newRetained(t)
		barrier.staged[intent.ProductShard] = false
		err := settleAbortedProductRegistryTarget(t.Context(), &productRegistryAuthorityModel{registry: r}, barrier,
			intent, payload, &current, func() error { return nil })
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	})
	t.Run("retained competing claim is preserved", func(t *testing.T) {
		r, barrier := newRetained(t, productRegistryName)
		nameKey, err := productRegistryNameKey(intent.NamespaceUID, payload.Previous.Name)
		require.NoError(t, err)
		entry := r.entries[nameKey]
		claim, err := productRegistryDecodeClaim(entry)
		require.NoError(t, err)
		claim.UID = registryTestUUIDValue
		entry.Payload, err = json.Marshal(claim)
		require.NoError(t, err)
		r.entries[nameKey] = entry
		err = settleAbortedProductRegistryTarget(t.Context(), &productRegistryAuthorityModel{registry: r}, barrier,
			intent, payload, &current, func() error { return nil })
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
		require.Equal(t, entry, r.entries[nameKey])
	})
	for _, kinds := range [][]string{nil, {productRegistryAuthority}, {productRegistryName}, {productRegistryUID},
		{productRegistryAuthority, productRegistryName}, {productRegistryAuthority, productRegistryUID}} {
		t.Run("cleaning-retained-"+fmt.Sprint(kinds), func(t *testing.T) {
			r, barrier := newRetained(t, kinds...)
			r.fence = productRegistryFence{3, gocql.UUID{}, productRegistryCleaning}
			// Cleanup may have released or never acquired the source barrier.
			barrier.state = productRegistrySourceBarrier{}
			barrier.grant = nil
			store := &productRegistryAuthorityModel{registry: r}
			require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), store, barrier,
				intent, payload, &current, func() error { return nil }))
			require.NoError(t, settleAbortedProductRegistryTarget(t.Context(), &productRegistryAuthorityModel{registry: r},
				barrier, intent, payload, &current, func() error { return nil }))
			authorityKey, err := productRegistryAuthorityKey(intent.NamespaceUID, intent.ProductUID, intent.CreationTimestamp)
			require.NoError(t, err)
			if entry, found := r.entries[authorityKey]; found {
				image, err := productRegistryDecodeAuthority(entry)
				require.NoError(t, err)
				require.Equal(t, current.TranslationSourceIdentity, image.TranslationSourceIdentity)
			}
		})
	}
	for _, keepAuthority := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleaning-retained-stale-takeover-%v", keepAuthority), func(t *testing.T) {
			var kinds []string
			if keepAuthority {
				kinds = append(kinds, productRegistryAuthority)
			}
			r, barrier := newRetained(t, kinds...)
			r.fence = productRegistryFence{3, gocql.UUID{}, productRegistryCleaning}
			store := &productRegistryAuthorityModel{registry: r}
			err := settleAbortedProductRegistryTarget(t.Context(), store, barrier, intent, payload, &current, func() error {
				r.fence = productRegistryFence{4, registryTestUUIDValue, productRegistryRecovering}
				return nil
			})
			require.ErrorIs(t, err, datastore.ErrConflict)
		})
	}
}
