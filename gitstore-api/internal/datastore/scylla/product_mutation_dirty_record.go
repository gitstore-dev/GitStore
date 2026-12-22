// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const productDirtyLogPrefix = "~drift/"
const productDirtyNamespaceLifecycle = "namespace-lifecycle"

type productDirtyRecord struct {
	NamespaceUID string    `json:"namespace_uid"`
	ProductUID   string    `json:"product_uid"`
	OperationID  string    `json:"operation_id"`
	Created      time.Time `json:"created"`
	Names        []string  `json:"names"`
	Kind         string    `json:"kind,omitempty"`
}

func productDirtyRecordFromIntent(intent productMutationIntent) (productDirtyRecord, error) {
	record := productDirtyRecord{
		NamespaceUID: intent.NamespaceUID.String(), ProductUID: intent.ProductUID.String(),
		OperationID: intent.OperationID, Created: intent.CreationTimestamp.UTC(),
	}
	if intent.NamespaceUID == (gocql.UUID{}) || intent.ProductUID == (gocql.UUID{}) ||
		intent.QueueShard != productNamespaceShard(intent.ProductUID.String()) ||
		intent.ProductShard != intent.QueueShard || intent.CreationTimestamp.IsZero() {
		return productDirtyRecord{}, datastore.ErrRepairRequired
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return productDirtyRecord{}, err
	}
	if (intent.Operation == "create" && (payload.Previous != nil || payload.Next == nil)) ||
		(intent.Operation == "delete" && (payload.Previous == nil || payload.Next != nil)) ||
		((intent.Operation == "update" || intent.Operation == "update-status" || intent.Operation == "translation-backfill") && (payload.Previous == nil || payload.Next == nil)) ||
		(intent.Operation != "create" && intent.Operation != "delete" && intent.Operation != "update" && intent.Operation != "update-status" && intent.Operation != "translation-backfill") {
		return productDirtyRecord{}, datastore.ErrRepairRequired
	}
	for _, row := range []*productRow{payload.Previous, payload.Next} {
		if row == nil {
			continue
		}
		if row.NamespaceUID != intent.NamespaceUID || row.UID != intent.ProductUID || row.Name == "" ||
			!scyllaTimestampEqual(row.CreationTimestamp, intent.CreationTimestamp) {
			return productDirtyRecord{}, datastore.ErrRepairRequired
		}
		record.Names = append(record.Names, row.Name)
	}
	sort.Strings(record.Names)
	if len(record.Names) == 2 && record.Names[0] == record.Names[1] {
		record.Names = record.Names[:1]
	}
	if err := validateProductDirtyRecord(record); err != nil {
		return productDirtyRecord{}, err
	}
	return record, nil
}

func validateProductDirtyRecord(record productDirtyRecord) error {
	for _, value := range []string{record.NamespaceUID, record.OperationID} {
		id, err := gocql.ParseUUID(value)
		if err != nil || id == (gocql.UUID{}) || id.String() != value {
			return datastore.ErrRepairRequired
		}
	}
	if record.Kind == productDirtyNamespaceLifecycle {
		if record.ProductUID != "" || !record.Created.IsZero() || record.Names != nil {
			return datastore.ErrRepairRequired
		}
		return nil
	}
	id, err := gocql.ParseUUID(record.ProductUID)
	if record.Kind != "" || err != nil || id == (gocql.UUID{}) || id.String() != record.ProductUID {
		return datastore.ErrRepairRequired
	}
	if record.Created.IsZero() || len(record.Names) < 1 || len(record.Names) > 2 ||
		record.Names[0] == "" || len(record.Names) == 2 && record.Names[0] >= record.Names[1] {
		return datastore.ErrRepairRequired
	}
	return nil
}

func encodeProductDirtyRecord(record productDirtyRecord) ([]byte, error) {
	if err := validateProductDirtyRecord(record); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(record)
	if err != nil || len(raw) > productMutationIntentMaxBytes {
		return nil, datastore.ErrRepairRequired
	}
	return raw, nil
}

func encodeProductDirtyNamespaceLifecycle(namespace gocql.UUID, operation string) ([]byte, error) {
	return encodeProductDirtyRecord(productDirtyRecord{
		NamespaceUID: namespace.String(), OperationID: operation, Kind: productDirtyNamespaceLifecycle,
	})
}

func decodeProductDirtyRecord(raw []byte) (productDirtyRecord, error) {
	var record productDirtyRecord
	if len(raw) == 0 || len(raw) > productMutationIntentMaxBytes || json.Unmarshal(raw, &record) != nil {
		return record, datastore.ErrRepairRequired
	}
	canonical, err := encodeProductDirtyRecord(record)
	if err != nil || string(canonical) != string(raw) {
		return productDirtyRecord{}, datastore.ErrRepairRequired
	}
	return record, nil
}

func productDirtyLogKey(generation gocql.UUID, revision int64) (string, error) {
	if generation == (gocql.UUID{}) || revision < 1 {
		return "", datastore.ErrRepairRequired
	}
	return fmt.Sprintf("%s%s/%020d", productDirtyLogPrefix, generation, revision), nil
}

func parseProductDirtyLogKey(key string) (gocql.UUID, int64, error) {
	parts := strings.Split(strings.TrimPrefix(key, productDirtyLogPrefix), "/")
	if !strings.HasPrefix(key, productDirtyLogPrefix) || len(parts) != 2 || len(parts[1]) != 20 {
		return gocql.UUID{}, 0, datastore.ErrRepairRequired
	}
	generation, err := gocql.ParseUUID(parts[0])
	if err != nil || generation == (gocql.UUID{}) || generation.String() != parts[0] {
		return gocql.UUID{}, 0, datastore.ErrRepairRequired
	}
	revision, err := strconv.ParseUint(parts[1], 10, 63)
	if err != nil || revision == 0 || revision > math.MaxInt64 || fmt.Sprintf("%020d", revision) != parts[1] {
		return gocql.UUID{}, 0, datastore.ErrRepairRequired
	}
	return generation, int64(revision), nil
}
