// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func testCollectionCursor() (CollectionCursor, CollectionCursorBinding, time.Time) {
	now := time.Unix(1_800_000_000, 0)
	binding := CollectionCursorBinding{Namespace: "acme", CollectionUID: uuid.NewString(), Scope: "scope-a"}
	return CollectionCursor{
		Namespace: binding.Namespace, CollectionUID: binding.CollectionUID, Scope: binding.Scope,
		Evaluation: 7, Position: uuid.NewString(), Started: now,
	}, binding, now
}

func TestCollectionCursorRoundTripsAndStaysBoundToItsTraversal(t *testing.T) {
	cursor, binding, now := testCollectionCursor()
	got, err := DecodeCollectionCursor(EncodeCollectionCursor(cursor), binding, now.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, cursor, got)
	assert.NotContains(t, EncodeCollectionCursor(cursor), "=", "the encoding is URL safe and unpadded")
}

// Every way a cursor can stop being the traversal it was issued for fails
// closed with its own error: it never restarts, switches evaluation or drops
// members silently.
func TestCollectionCursorFailsClosedOnInvalidityExpiryAndScopeChange(t *testing.T) {
	cursor, binding, now := testCollectionCursor()
	valid := EncodeCollectionCursor(cursor)

	otherNamespace := binding
	otherNamespace.Namespace = "other"
	recreated := binding
	recreated.CollectionUID = uuid.NewString()
	narrowed := binding
	narrowed.Scope = "scope-b"

	for name, tc := range map[string]struct {
		encoded string
		binding CollectionCursorBinding
		at      time.Time
		want    error
	}{
		"not base64":         {"%%%", binding, now, ErrCollectionCursorInvalid},
		"not json":           {base64.RawURLEncoding.EncodeToString([]byte("nope")), binding, now, ErrCollectionCursorInvalid},
		"oversized":          {strings.Repeat("a", 4097), binding, now, ErrCollectionCursorInvalid},
		"unknown field":      {base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"extra":1}`)), binding, now, ErrCollectionCursorInvalid},
		"unknown version":    {base64.RawURLEncoding.EncodeToString([]byte(`{"v":2}`)), binding, now, ErrCollectionCursorInvalid},
		"other namespace":    {valid, otherNamespace, now, ErrCollectionCursorInvalid},
		"recreated":          {valid, recreated, now, ErrCollectionCursorInvalidated},
		"authorized scope":   {valid, narrowed, now, ErrCollectionCursorInvalidated},
		"expired":            {valid, binding, now.Add(CollectionTraversalMaxAge + time.Second), ErrCollectionCursorExpired},
		"issued in future":   {valid, binding, now.Add(-2 * time.Minute), ErrCollectionCursorInvalid},
		"empty":              {"", binding, now, ErrCollectionCursorInvalid},
		"position not a uid": {EncodeCollectionCursor(CollectionCursor{Namespace: "acme", CollectionUID: binding.CollectionUID, Scope: binding.Scope, Evaluation: 7, Position: "x", Started: now}), binding, now, ErrCollectionCursorInvalid},
		"no evaluation":      {EncodeCollectionCursor(CollectionCursor{Namespace: "acme", CollectionUID: binding.CollectionUID, Scope: binding.Scope, Position: uuid.NewString(), Started: now}), binding, now, ErrCollectionCursorInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeCollectionCursor(tc.encoded, tc.binding, tc.at)
			require.ErrorIs(t, err, tc.want)
		})
	}

	_, err := DecodeCollectionCursor(valid, binding, now.Add(CollectionTraversalMaxAge))
	require.NoError(t, err, "a traversal is valid for exactly its maximum age")
}

func TestCollectionCursorErrorsCarryDistinctGraphQLCodes(t *testing.T) {
	for want, err := range map[string]error{
		"INVALID_CURSOR":     ErrCollectionCursorInvalid,
		"CURSOR_EXPIRED":     ErrCollectionCursorExpired,
		"CURSOR_INVALIDATED": ErrCollectionCursorInvalidated,
	} {
		var gqlErr *gqlerror.Error
		require.ErrorAs(t, collectionCursorGraphQLError(err), &gqlErr)
		assert.Equal(t, want, gqlErr.Extensions["code"])
	}
}
