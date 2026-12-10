// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Keyset cursor encoding and decoding for stable, opaque Relay pagination

package resolver

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// KeysetCursor represents a stable keyset position for pagination.
// It encodes createdAt + id so we can implement keyset/seek pagination in both memdb and ScyllaDB.
type KeysetCursor struct {
	CreatedAt    time.Time
	ID           string
	NamespaceUID string
}

// EncodeKeysetCursor returns an opaque base64-encoded cursor from a keyset position.
func EncodeKeysetCursor(createdAt time.Time, id string) string {
	// Format: "keyset|RFC3339_TIMESTAMP|ID" (using | as separator to avoid timestamp colons)
	payload := fmt.Sprintf("keyset|%s|%s", createdAt.Format(time.RFC3339Nano), id)
	return base64.StdEncoding.EncodeToString([]byte(payload))
}

// EncodeProductKeysetCursor binds a Product cursor to one Namespace incarnation.
func EncodeProductKeysetCursor(namespaceUID string, createdAt time.Time, id string) string {
	if namespaceUID == "" {
		return EncodeKeysetCursor(createdAt, id)
	}
	payload := fmt.Sprintf("keyset|%s|%s|%s", namespaceUID, createdAt.Format(time.RFC3339Nano), id)
	return base64.StdEncoding.EncodeToString([]byte(payload))
}

// DecodeKeysetCursor decodes an opaque cursor into createdAt and id.
// Returns an error if the cursor is invalid.
func DecodeKeysetCursor(cursor string) (*KeysetCursor, error) {
	decoded, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 encoding: %w", err)
	}

	parts := strings.SplitN(string(decoded), "|", 4)
	if len(parts) < 3 || parts[0] != "keyset" {
		return nil, fmt.Errorf("invalid cursor format: expected 'keyset|TIMESTAMP|ID'")
	}

	namespaceUID, timestamp, id := "", parts[1], parts[2]
	if len(parts) == 4 {
		if _, err := uuid.Parse(parts[1]); err == nil {
			namespaceUID, timestamp, id = parts[1], parts[2], parts[3]
		} else {
			id = strings.Join(parts[2:], "|")
		}
	}
	createdAt, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return nil, fmt.Errorf("invalid cursor timestamp: %w", err)
	}

	return &KeysetCursor{
		CreatedAt:    createdAt,
		ID:           id,
		NamespaceUID: namespaceUID,
	}, nil
}
