// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func observeProductMutationSample(now time.Time, operation string, attempt *int, class *string, written *int64, sample *datastore.ProductMutationRecoverySample) {
	id, err := gocql.ParseUUID(operation)
	if err != nil || id == (gocql.UUID{}) || id.String() != operation {
		return
	}
	sample.Pending++
	if attempt != nil && *attempt > 0 {
		sample.Retried++
	}
	if class != nil && *class == "conflict" {
		sample.Conflicts++
	}
	if written != nil && *written > 0 {
		age := max(0, now.Sub(time.UnixMicro(*written)).Seconds())
		sample.Aged++
		sample.OldestAge = max(sample.OldestAge, age)
	}
}

// SampleProductMutationRecovery observes one bounded prefix of one shard.
// The result is a sample, not an exact queue depth or global oldest age.
func (s *scyllaDatastore) SampleProductMutationRecovery(ctx context.Context, shard int, limit int) (datastore.ProductMutationRecoverySample, error) {
	if shard < 0 || shard >= productNamespaceShardCount || limit < 1 || limit > 64 {
		return datastore.ProductMutationRecoverySample{}, datastore.ErrInvalidArgument
	}
	iter := s.session.Session.Query(
		"SELECT operation_id,attempt,last_error_class,writetime(intent_payload) FROM "+productMutationIntentTable+
			" WHERE queue_shard=? AND operation_id > '' AND operation_id < '~' LIMIT ?", int8(shard), limit,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(limit).Iter()
	now := time.Now()
	var sample datastore.ProductMutationRecoverySample
	for {
		var operation string
		var attempt *int
		var class *string
		var written *int64
		if !iter.Scan(&operation, &attempt, &class, &written) {
			break
		}
		observeProductMutationSample(now, operation, attempt, class, written, &sample)
	}
	return sample, iter.Close()
}
