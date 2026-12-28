// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// CollectionTraversalMaxAge is how long a traversal may continue after it
// started. It is shorter than datastore.CollectionMembershipRetention by a
// margin: rows a newer evaluation closes stay readable for the retention
// window, and the margin covers the time that evaluation spent being derived,
// so a continuation never reads a pinned evaluation whose rows have expired.
const CollectionTraversalMaxAge = 15 * time.Minute

const (
	collectionCursorVersion = 1
	collectionCursorMaxLen  = 4096
	// collectionCursorSkew tolerates clock differences between API replicas.
	collectionCursorSkew = time.Minute
)

var (
	// ErrCollectionCursorInvalid: malformed, or bound to another namespace.
	ErrCollectionCursorInvalid = errors.New("collection cursor is invalid")
	// ErrCollectionCursorExpired: the traversal outlived CollectionTraversalMaxAge.
	ErrCollectionCursorExpired = errors.New("collection cursor has expired")
	// ErrCollectionCursorInvalidated: the Collection was deleted and recreated
	// or the caller's authorized scope changed since the traversal started.
	ErrCollectionCursorInvalidated = errors.New("collection cursor was invalidated")
)

// CollectionCursor is one position of a membership traversal. It pins the
// evaluation the traversal started on and is bound to the Collection
// incarnation, namespace and authorized scope it was issued for.
type CollectionCursor struct {
	Namespace     string
	CollectionUID string
	// Scope identifies the caller's authorized scope for the Collection. It is
	// opaque here; the connection resolver derives it from authorization.
	Scope string
	// Evaluation is the published evaluation every page of the traversal reads.
	Evaluation int64
	// Position is the Product UID of the item the cursor names.
	Position string
	// Started is when the traversal began; it bounds the traversal, not a page.
	Started time.Time
}

// CollectionCursorBinding is what a presented cursor must match.
type CollectionCursorBinding struct {
	Namespace, CollectionUID, Scope string
}

type collectionCursorWire struct {
	Version       int    `json:"v"`
	Namespace     string `json:"ns"`
	CollectionUID string `json:"c"`
	Scope         string `json:"s"`
	Evaluation    int64  `json:"e"`
	Position      string `json:"p"`
	Started       int64  `json:"t"`
}

// EncodeCollectionCursor returns the opaque, URL-safe form of c.
func EncodeCollectionCursor(c CollectionCursor) string {
	raw, _ := json.Marshal(collectionCursorWire{
		Version: collectionCursorVersion, Namespace: c.Namespace, CollectionUID: c.CollectionUID, Scope: c.Scope,
		Evaluation: c.Evaluation, Position: c.Position, Started: c.Started.Unix(),
	})
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeCollectionCursor validates an opaque cursor against the traversal it
// must belong to. It never repairs: every mismatch is an error the caller
// reports, so a traversal cannot silently restart or change evaluation.
func DecodeCollectionCursor(encoded string, want CollectionCursorBinding, now time.Time) (CollectionCursor, error) {
	if encoded == "" || len(encoded) > collectionCursorMaxLen {
		return CollectionCursor{}, ErrCollectionCursorInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return CollectionCursor{}, ErrCollectionCursorInvalid
	}
	var wire collectionCursorWire
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&wire) != nil || wire.Version != collectionCursorVersion ||
		wire.Evaluation < 1 || uuid.Validate(wire.Position) != nil {
		return CollectionCursor{}, ErrCollectionCursorInvalid
	}
	cursor := CollectionCursor{
		Namespace: wire.Namespace, CollectionUID: wire.CollectionUID, Scope: wire.Scope,
		Evaluation: wire.Evaluation, Position: wire.Position, Started: time.Unix(wire.Started, 0),
	}
	if cursor.Namespace != want.Namespace {
		return CollectionCursor{}, ErrCollectionCursorInvalid
	}
	if cursor.Started.After(now.Add(collectionCursorSkew)) {
		return CollectionCursor{}, ErrCollectionCursorInvalid
	}
	if now.Sub(cursor.Started) > CollectionTraversalMaxAge {
		return CollectionCursor{}, ErrCollectionCursorExpired
	}
	if cursor.CollectionUID != want.CollectionUID || cursor.Scope != want.Scope {
		return CollectionCursor{}, ErrCollectionCursorInvalidated
	}
	return cursor, nil
}

// collectionCursorGraphQLError reports a cursor error with a stable code.
func collectionCursorGraphQLError(err error) error {
	code := "INVALID_CURSOR"
	switch {
	case errors.Is(err, ErrCollectionCursorExpired):
		code = "CURSOR_EXPIRED"
	case errors.Is(err, ErrCollectionCursorInvalidated):
		code = "CURSOR_INVALIDATED"
	}
	return &gqlerror.Error{Message: err.Error(), Extensions: map[string]any{"code": code}}
}
