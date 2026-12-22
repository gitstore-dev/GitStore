// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func productRegistryCreateRecoveryFixture(t *testing.T) (productRegistryImportedAuthority, productMutationIntent) {
	t.Helper()
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	image.MutationOperationID = "11111111-1111-4111-8111-111111111111"
	intent := productMutationIntent{
		Operation: "create", OperationID: image.MutationOperationID,
		NamespaceUID: image.NamespaceUID, ProductUID: image.UID,
		CreationTimestamp: image.CreationTimestamp, TargetResourceVersion: image.ResourceVersion,
	}
	payload, err := json.Marshal(productMutationPayload{Next: &image.productRow})
	require.NoError(t, err)
	intent.Payload = string(payload)
	return image, intent
}

func TestProductRegistryCreateRecoveryValidatesBirthGrantToken(t *testing.T) {
	image, intent := productRegistryCreateRecoveryFixture(t)
	image.APIVersion, image.Kind, image.Generation = "catalog.gitstore.dev/v1beta1", "Product", 1
	image.Spec = `{"title":"Parent"}`
	digest, err := translation.TargetContentDigestStringSpec(t.Context(), image.APIVersion, image.Kind, image.Spec, image.Body)
	require.NoError(t, err)
	source := translationTargetSourceRecord{
		TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
			NamespaceUID: image.NamespaceUID.String(), ContentDigest: digest,
		},
		MutationID: intent.OperationID,
	}
	raw, err := json.Marshal(source)
	require.NoError(t, err)
	image.TranslationSourceIdentity = string(raw)
	future, write, err := planProductTranslationBirth(&image.productRow)
	require.NoError(t, err)
	require.NotNil(t, future)
	require.NotNil(t, write)
	payload := productMutationPayload{Next: &image.productRow, BirthGrant: &productTranslationTargetGrant{
		Future: future, Intent: *write, RevocationToken: uuid.NewString(),
	}}
	raw, err = json.Marshal(payload)
	require.NoError(t, err)
	intent.Payload = string(raw)
	require.NoError(t, validateProductTranslationBirthGrantPayload(t.Context(), intent, payload))

	source.WriteToken = future.Token
	raw, err = json.Marshal(source)
	require.NoError(t, err)
	committed := image
	committed.TranslationSourceIdentity = string(raw)
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, committed, intent.OperationID))
	row, err := resolveProductRegistryCreate(t.Context(), store, intent, &image.productRow)
	require.NoError(t, err)
	require.Equal(t, committed.productRow, *row)
	changedGrant := *payload.BirthGrant
	changedFuture := *changedGrant.Future
	changedFuture.Token = uuid.NewString()
	changedGrant.Future = &changedFuture
	changedPayload := payload
	changedPayload.BirthGrant = &changedGrant
	changedRaw, err := json.Marshal(changedPayload)
	require.NoError(t, err)
	changedIntent := intent
	changedIntent.Payload = string(changedRaw)
	_, err = resolveProductRegistryCreate(t.Context(), store, changedIntent, &image.productRow)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)

	key := productRegistryKey{productRegistryProgress, "mutation/" + intent.OperationID}
	original := registry.entries[key]
	for _, mutation := range []string{"wrong token", "missing token", "changed body"} {
		t.Run(mutation, func(t *testing.T) {
			var record productRegistryMutationRecord
			require.NoError(t, json.Unmarshal(original.Payload, &record))
			switch mutation {
			case "wrong token", "missing token":
				var changed translationTargetSourceRecord
				require.NoError(t, json.Unmarshal([]byte(record.After.TranslationSourceIdentity), &changed))
				changed.WriteToken = ""
				if mutation == "wrong token" {
					changed.WriteToken = uuid.NewString()
				}
				sourceJSON, err := json.Marshal(changed)
				require.NoError(t, err)
				record.After.TranslationSourceIdentity = string(sourceJSON)
			case "changed body":
				record.After.Body = "different"
			}
			encoded, err := json.Marshal(record)
			require.NoError(t, err)
			changed := original
			changed.Payload = encoded
			registry.entries[key] = changed
			_, err = resolveProductRegistryCreate(t.Context(), store, intent, &image.productRow)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			registry.entries[key] = original
		})
	}
}

func TestProductRegistryCreateRecoveryFencesDelayedCommit(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry, loseAck: true}
	image, intent := productRegistryCreateRecoveryFixture(t)
	row, err := resolveProductRegistryCreate(t.Context(), store, intent, &image.productRow)
	require.NoError(t, err)
	require.Nil(t, row)
	restarted := &productRegistryAuthorityModel{registry: registry}
	row, err = resolveProductRegistryCreate(t.Context(), restarted, intent, &image.productRow)
	require.NoError(t, err)
	require.Nil(t, row)
	require.ErrorIs(t, createProductRegistryAuthority(t.Context(), restarted, image, intent.OperationID), datastore.ErrConflict)
	key, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	require.NotContains(t, registry.entries, key)
}

func TestProductRegistryCreateAbortWithoutActiveRegistry(t *testing.T) {
	for _, fence := range []productRegistryFence{{}, {1, gocql.UUID{}, productRegistryCleaning}} {
		registry := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
		image, intent := productRegistryCreateRecoveryFixture(t)
		interrupted := &productRegistryAuthorityModel{registry: registry, loseAck: true, loseReads: true}
		_, err := resolveProductRegistryCreate(t.Context(), interrupted, intent, &image.productRow)
		require.Error(t, err)
		restarted := &productRegistryAuthorityModel{registry: registry}
		row, err := resolveProductRegistryCreate(t.Context(), restarted, intent, &image.productRow)
		require.NoError(t, err)
		require.Nil(t, row)
		registry.fence = productRegistryFence{1, gocql.UUID{}, productRegistryActive}
		require.ErrorIs(t, createProductRegistryAuthority(t.Context(), restarted, image, intent.OperationID), datastore.ErrConflict)
	}
}

func TestProductRegistryCreateRecoveryFollowsCommittedAuthority(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	writer := &productRegistryAuthorityModel{registry: registry}
	image, intent := productRegistryCreateRecoveryFixture(t)
	frozen := image.productRow
	image.FenceGeneration = 2
	require.NoError(t, createProductRegistryAuthority(t.Context(), writer, image, intent.OperationID))
	restarted := &productRegistryAuthorityModel{registry: registry}
	row, err := resolveProductRegistryCreate(t.Context(), restarted, intent, &frozen)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, image.productRow, *row)
	frozen.Body = "different"
	_, err = resolveProductRegistryCreate(t.Context(), restarted, intent, &frozen)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductRegistryCommittedCreateRecoveryDuringImport(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image, intent := productRegistryCreateRecoveryFixture(t)
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, intent.OperationID))
	registry.fence = productRegistryFence{2, registryTestUUIDValue, productRegistryRecovering}
	restarted := &productRegistryAuthorityModel{registry: registry}
	row, err := resolveProductRegistryCreate(t.Context(), restarted, intent, &image.productRow)
	require.NoError(t, err)
	require.Equal(t, image.UID, row.UID)
	require.ErrorIs(t, createProductRegistryAuthority(t.Context(), store, image, intent.OperationID), datastore.ErrProjectionNotReady)
	registry.fence = productRegistryFence{3, gocql.UUID{}, productRegistryCleaning}
	row, err = resolveProductRegistryCreate(t.Context(), restarted, intent, &image.productRow)
	require.NoError(t, err)
	require.Equal(t, image.UID, row.UID)
	registry.fence.Owner = registryTestUUIDValue
	_, err = resolveProductRegistryCreate(t.Context(), restarted, intent, &image.productRow)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductRegistryCommittedCreateRacesCleanup(t *testing.T) {
	active := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	registry := &productRegistryModel{fence: active, entries: map[productRegistryKey]productRegistryEntry{}}
	writer := &productRegistryAuthorityModel{registry: registry}
	image, intent := productRegistryCreateRecoveryFixture(t)
	require.NoError(t, createProductRegistryAuthority(t.Context(), writer, image, intent.OperationID))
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
		_, err := resolveProductRegistryCreate(t.Context(), recovery, intent, &image.productRow)
		result <- err
	}()
	<-waiting
	registry.mu.Lock()
	registry.fence = productRegistryFence{2, gocql.UUID{}, productRegistryCleaning}
	registry.mu.Unlock()
	close(release)
	require.NoError(t, <-result)
	stale := productRegistryChange{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryUID, "late"}, Version: 1}}
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), active, []productRegistryChange{stale}, registry.execute), datastore.ErrConflict)
}

func TestProductRegistryCreateRecoveryNormalizesEmptyMaps(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image, intent := productRegistryCreateRecoveryFixture(t)
	image.Labels, image.Annotations = map[string]string{}, map[string]string{}
	raw, err := json.Marshal(productMutationPayload{Next: &image.productRow})
	require.NoError(t, err)
	intent.Payload = string(raw)
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, intent.OperationID))
	row, err := resolveProductRegistryCreate(t.Context(), store, intent, &image.productRow)
	require.NoError(t, err)
	require.Nil(t, row.Labels)
	require.Nil(t, row.Annotations)
	retry := image
	retry.Labels, retry.Annotations = nil, nil
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, retry, intent.OperationID))
	retry.Labels = map[string]string{"different": "value"}
	require.ErrorIs(t, createProductRegistryAuthority(t.Context(), store, retry, intent.OperationID), datastore.ErrConflict)
}

func TestProductRegistryCreateRecoveryRacesCommit(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	writer := &productRegistryAuthorityModel{registry: registry}
	recovery := &productRegistryAuthorityModel{registry: registry}
	image, intent := productRegistryCreateRecoveryFixture(t)
	key := productRegistryKey{productRegistryProgress, "mutation/" + intent.OperationID}
	var once sync.Once
	recovery.afterRead = func(read productRegistryKey) {
		if read == key {
			once.Do(func() {
				require.NoError(t, createProductRegistryAuthority(t.Context(), writer, image, intent.OperationID))
			})
		}
	}
	row, err := resolveProductRegistryCreate(t.Context(), recovery, intent, &image.productRow)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, image.UID, row.UID)
}

func TestProductRegistryCreateProjectionMatchesCommittedImage(t *testing.T) {
	image, intent := productRegistryCreateRecoveryFixture(t)
	projection := image.productRow
	projection.FenceGeneration = 3
	projection.NamespaceState = "ACTIVE"
	projection.LifecycleOperationID = intent.OperationID
	projection.MutationOperationID = ""
	require.True(t, productRegistryCreateProjectionMatches(&image.productRow, &projection, intent.OperationID))
	projection.Body = "different"
	require.False(t, productRegistryCreateProjectionMatches(&image.productRow, &projection, intent.OperationID))
	projection.Body = image.Body
	projection.MutationOperationID = "22222222-2222-4222-8222-222222222222"
	require.False(t, productRegistryCreateProjectionMatches(&image.productRow, &projection, intent.OperationID))
}

func TestProductRegistryUnboundAbortResumesFrozenIntent(t *testing.T) {
	ctx := t.Context()
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image, intent := productRegistryCreateRecoveryFixture(t)
	legacy, err := productRegistryMutationChange(intent.OperationID, "abort-create", nil, nil)
	require.NoError(t, err)
	legacy.Entry.Tombstone = true
	require.NoError(t, store.abortCreate(ctx, legacy))
	row, err := resolveProductRegistryCreate(ctx, store, intent, &image.productRow)
	require.NoError(t, err)
	require.Nil(t, row)
	require.Equal(t, legacy.Entry, registry.entries[legacy.Entry.Key])
	require.ErrorIs(t, createProductRegistryAuthority(ctx, store, image, intent.OperationID), datastore.ErrConflict)

	changed := intent
	changed.ProductUID = registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd")
	_, err = resolveProductRegistryCreate(ctx, store, changed, &image.productRow)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	for _, invalid := range []productRegistryEntry{
		{Key: legacy.Entry.Key, Version: 2, Payload: legacy.Entry.Payload, Tombstone: true},
		{Key: legacy.Entry.Key, Version: 1, Payload: legacy.Entry.Payload},
		{Key: legacy.Entry.Key, Version: 1, Payload: append(append([]byte(nil), legacy.Entry.Payload...), ' '), Tombstone: true},
	} {
		registry.entries[legacy.Entry.Key] = invalid
		_, err = resolveProductRegistryCreate(ctx, store, intent, &image.productRow)
		require.Error(t, err)
	}
}
