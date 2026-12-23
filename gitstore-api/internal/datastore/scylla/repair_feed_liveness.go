// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/repair"
)

// repairFeedMaxLag bounds how far the oldest durable private stream cursor may
// trail the checking replica's clock. It covers the lease TTL, the default CDC
// confidence window, stream batch rotation and NTP-bounded clock skew.
const repairFeedMaxLag = 2 * time.Minute

// repairFeedFutureTolerance matches the future-progress limit in SaveProgress.
const repairFeedFutureTolerance = 30 * time.Second

// checkRepairFeedLiveness proves private feed liveness from the durable CDC
// frontier, never from lease holder or expiry. A cursor value is the CDC time
// its window covered, not the commit time of the write that stored it, so a
// delayed, resurrected or fence-rejected write can only make the feed look
// staler. A crashed holder or stalled consumer cannot advance it.
func checkRepairFeedLiveness(ctx context.Context, load func(context.Context, string) (repair.Checkpoint, error), table string, now time.Time) error {
	unproven := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", repair.ErrFeedLivenessUnproven, fmt.Sprintf(format, args...))
	}
	root, err := load(ctx, repairCDCFamily)
	if errors.Is(err, repair.ErrCheckpointNotFound) {
		return unproven("no feed checkpoint")
	}
	if err != nil {
		return err
	}
	source := root.Sources[repairCDCSourceKey]
	if source.Generation == "" {
		return unproven("no feed generation")
	}
	if len(source.Pending) != 0 {
		return unproven("authoritative changes pending")
	}
	generation, err := time.Parse(time.RFC3339Nano, source.Generation)
	if err != nil || generation.IsZero() {
		return unproven("invalid feed generation")
	}
	streams := make([]string, 0, len(root.Sources))
	for key, stream := range root.Sources {
		if id, ok := strings.CutPrefix(key, repairCDCStreamKey); ok {
			if id == "" || stream.Generation != source.Generation {
				return unproven("stream inventory outside current generation")
			}
			streams = append(streams, id)
		}
	}
	if len(streams) == 0 || len(streams) > repairCDCMaxStreams {
		return unproven("invalid stream inventory")
	}
	private, err := load(ctx, repairCDCLeaseFamily)
	if errors.Is(err, repair.ErrCheckpointNotFound) {
		return unproven("no private reader checkpoint")
	}
	if err != nil {
		return err
	}
	var state repairCDCState
	raw := private.Sources[repairCDCStateKey(repairCDCFamily)].Cursor
	if raw == "" || json.Unmarshal([]byte(raw), &state) != nil || state.Epoch == 0 || state.Start.IsZero() {
		return unproven("invalid private reader state")
	}
	if state.Blocked {
		return unproven("private reader requires reconciliation")
	}
	if !state.Generation.Equal(generation) {
		return unproven("private reader generation differs from inventory")
	}
	var frontier time.Time
	for _, stream := range streams {
		position := state.Start
		if generation.After(position) {
			position = generation
		}
		if raw := private.Sources[repairCDCCursorKey(repairCDCFamily, state.Epoch, generation, table, stream)].Cursor; raw != "" {
			var cursor repairCDCCursor
			if json.Unmarshal([]byte(raw), &cursor) != nil || cursor.Time.Version() != 1 {
				return unproven("invalid stream cursor")
			}
			position = cursor.Time.Time()
		}
		if position.After(now.Add(repairFeedFutureTolerance)) {
			return unproven("stream frontier is in the future")
		}
		if frontier.IsZero() || position.Before(frontier) {
			frontier = position
		}
	}
	if lag := now.Sub(frontier); lag > repairFeedMaxLag {
		return unproven("stream frontier lags by %s", lag.Truncate(time.Millisecond))
	}
	return nil
}
