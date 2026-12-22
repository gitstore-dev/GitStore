// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/stretchr/testify/require"
)

func TestMarshalRepairCheckpointBoundsAndPreservesFeedState(t *testing.T) {
	checkpoint := repair.Checkpoint{
		Version: 4,
		Coverage: repair.CoverageState{
			Proof: json.RawMessage("null"),
		},
		Sources: map[string]repair.SourceProgress{
			"stream-1": {
				Generation: "generation-1",
				Cursor:     "cursor-1",
				Pending:    []repair.Candidate{{Key: "candidate-1", Payload: json.RawMessage(`{"uid":"uid-1"}`)}},
			},
		},
	}
	raw, err := marshalRepairCheckpoint(checkpoint)
	require.NoError(t, err)
	var got repair.Checkpoint
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Equal(t, checkpoint, got)

	oversized := repair.Checkpoint{
		Sources: map[string]repair.SourceProgress{
			"stream-1": {
				Pending: []repair.Candidate{{
					Key:     "candidate-1",
					Payload: json.RawMessage(`"` + strings.Repeat("x", maxRepairCheckpoint) + `"`),
				}},
			},
		},
	}
	_, err = marshalRepairCheckpoint(oversized)
	require.Error(t, err)
}
