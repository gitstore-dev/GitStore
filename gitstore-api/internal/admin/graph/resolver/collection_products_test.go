// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type productsFixture struct {
	r          *Resolver
	store      datastore.Datastore
	collection *datastore.Collection
	// members is the published membership at evaluation 1 in traversal order.
	members []string
}

func newProductsFixture(t *testing.T, count int, status string) *productsFixture {
	t.Helper()
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	collection := &datastore.Collection{
		UID: uuid.NewString(), Namespace: "acme", Name: "summer", APIVersion: "catalog.gitstore.dev/v1beta1",
		Kind: "Collection", ResourceVersion: "1", Generation: 2, Spec: json.RawMessage(`{"Title":"Summer"}`), Status: json.RawMessage(status),
	}
	require.NoError(t, store.CreateCollection(t.Context(), collection))
	members := make([]string, count)
	for i := range members {
		members[i] = seedProduct(t, store, "acme", "p-"+uuid.NewString()[:8]).UID
	}
	if count > 0 {
		_, err = store.(datastore.CollectionMembershipCapable).CollectionMembership().ApplyCollectionMembership(t.Context(),
			datastore.CollectionMembershipBatch{CollectionUID: collection.UID, Evaluation: 1, Add: members})
		require.NoError(t, err)
	}
	sort.Slice(members, func(i, j int) bool { return datastore.CollectionMembershipBefore(members[i], members[j]) })
	r, err := NewResolver(ResolverDeps{Store: store, Logger: zap.NewNop()})
	require.NoError(t, err)
	return &productsFixture{r: r, store: store, collection: collection, members: members}
}

func (f *productsFixture) products(t *testing.T, first, last *int32, after, before *string) *model.CollectionProductsConnection {
	t.Helper()
	conn, err := f.r.Collection().Products(t.Context(), &model.Collection{ID: mustEncodeNodeID(nodeKindCollection, f.collection.UID)}, first, after, last, before)
	require.NoError(t, err)
	return conn
}

func edgeUIDs(t *testing.T, conn *model.CollectionProductsConnection) []string {
	t.Helper()
	out := make([]string, len(conn.Edges))
	for i, e := range conn.Edges {
		uid, err := decodeNodeIDAs(nodeKindProduct, e.Node.ID)
		require.NoError(t, err)
		out[i] = uid
	}
	return out
}

func TestCollectionProductsServesThePublishedEvaluationWithItsCount(t *testing.T) {
	f := newProductsFixture(t, 5, completeStatus)

	conn := f.products(t, ptr(int32(10)), nil, nil, nil)

	assert.Equal(t, f.members, edgeUIDs(t, conn))
	assert.Equal(t, model.CollectionMembershipStateComplete, conn.State)
	require.NotNil(t, conn.Evaluation)
	assert.EqualValues(t, 1, *conn.Evaluation)
	require.NotNil(t, conn.EvaluatedGeneration)
	assert.EqualValues(t, 2, *conn.EvaluatedGeneration)
	require.NotNil(t, conn.TotalCount)
	assert.EqualValues(t, 8, *conn.TotalCount, "the count is the published one, never computed from the page")
	assert.False(t, conn.PageInfo.HasNextPage)
	assert.Equal(t, conn.Edges[0].Cursor, *conn.PageInfo.StartCursor)
	assert.Equal(t, conn.Edges[4].Cursor, *conn.PageInfo.EndCursor)
}

func TestCollectionProductsPagesForwardAndBackwardThroughCursors(t *testing.T) {
	f := newProductsFixture(t, 5, completeStatus)

	one := f.products(t, ptr(int32(2)), nil, nil, nil)
	assert.True(t, one.PageInfo.HasNextPage)
	two := f.products(t, ptr(int32(2)), nil, one.PageInfo.EndCursor, nil)
	three := f.products(t, ptr(int32(2)), nil, two.PageInfo.EndCursor, nil)
	assert.Equal(t, f.members, append(append(edgeUIDs(t, one), edgeUIDs(t, two)...), edgeUIDs(t, three)...))
	assert.False(t, three.PageInfo.HasNextPage)
	assert.True(t, three.PageInfo.HasPreviousPage)

	back := f.products(t, nil, ptr(int32(2)), nil, three.PageInfo.StartCursor)
	assert.Equal(t, f.members[2:4], edgeUIDs(t, back))
	assert.True(t, back.PageInfo.HasNextPage)
	assert.True(t, back.PageInfo.HasPreviousPage)
}

func TestCollectionProductsReportsEveryStateWithoutHidingIt(t *testing.T) {
	for name, tc := range map[string]struct {
		status     string
		state      model.CollectionMembershipState
		evaluation bool
	}{
		"pending": {`{"observedGeneration":2}`, model.CollectionMembershipStatePending, false},
		"stale":   {`{"observedGeneration":1,"resolved":{"memberCount":3,"evaluation":1}}`, model.CollectionMembershipStateStale, true},
		"failed": {`{"observedGeneration":2,"conditions":[{"type":"MembersResolved","status":"False"}],"resolved":{"memberCount":3,"evaluation":1}}`,
			model.CollectionMembershipStateFailed, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newProductsFixture(t, 3, tc.status)

			conn := f.products(t, nil, nil, nil, nil)

			assert.Equal(t, tc.state, conn.State)
			if tc.evaluation {
				assert.Equal(t, f.members, edgeUIDs(t, conn), "the last published evaluation is served")
				require.NotNil(t, conn.Evaluation)
				require.NotNil(t, conn.TotalCount)
			} else {
				assert.Empty(t, conn.Edges, "nothing is served before the first evaluation is published")
				assert.Nil(t, conn.Evaluation)
				assert.Nil(t, conn.EvaluatedGeneration)
				assert.Nil(t, conn.TotalCount)
			}
		})
	}
}

// A traversal keeps the evaluation it started on; the count belongs to the
// newest evaluation only, so a pinned older traversal reports none.
func TestCollectionProductsOmitsTheCountWhenThePinnedEvaluationIsNotTheNewest(t *testing.T) {
	f := newProductsFixture(t, 4, `{"observedGeneration":2,"resolved":{"memberCount":9,"evaluation":2}}`)
	cursor := EncodeCollectionCursor(CollectionCursor{
		Namespace: "acme", CollectionUID: f.collection.UID, Scope: collectionProductsScope, Evaluation: 1, Position: f.members[0], Started: f.r.clock.Now(),
	})

	conn := f.products(t, ptr(int32(10)), nil, &cursor, nil)

	assert.Equal(t, f.members[1:], edgeUIDs(t, conn))
	require.NotNil(t, conn.Evaluation)
	assert.EqualValues(t, 1, *conn.Evaluation)
	assert.Nil(t, conn.TotalCount)
}

func TestCollectionProductsMapsCursorFailuresToStableCodes(t *testing.T) {
	f := newProductsFixture(t, 3, completeStatus)
	cursor := func(mutate func(*CollectionCursor)) *string {
		c := CollectionCursor{Namespace: "acme", CollectionUID: f.collection.UID, Scope: collectionProductsScope, Evaluation: 1, Position: f.members[0], Started: f.r.clock.Now()}
		mutate(&c)
		encoded := EncodeCollectionCursor(c)
		return &encoded
	}
	for name, tc := range map[string]struct {
		after *string
		code  string
	}{
		"malformed":   {ptr("not-a-cursor"), "INVALID_CURSOR"},
		"other scope": {cursor(func(c *CollectionCursor) { c.Scope = "product.read" }), "CURSOR_INVALIDATED"},
		"recreated":   {cursor(func(c *CollectionCursor) { c.CollectionUID = uuid.NewString() }), "CURSOR_INVALIDATED"},
		"expired":     {cursor(func(c *CollectionCursor) { c.Started = time.Now().Add(-CollectionTraversalMaxAge - time.Minute) }), "CURSOR_EXPIRED"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.r.Collection().Products(t.Context(), &model.Collection{ID: mustEncodeNodeID(nodeKindCollection, f.collection.UID)}, nil, tc.after, nil, nil)
			assert.Equal(t, tc.code, gqlCode(t, err))
		})
	}
}

func TestCollectionProductsRejectsContradictoryPagingArguments(t *testing.T) {
	f := newProductsFixture(t, 1, completeStatus)
	_, err := f.r.Collection().Products(t.Context(), &model.Collection{ID: mustEncodeNodeID(nodeKindCollection, f.collection.UID)}, ptr(int32(1)), nil, ptr(int32(1)), nil)
	assert.Equal(t, "BAD_USER_INPUT", gqlCode(t, err))
}

// A member whose Product was deleted after the evaluation, or that now lives
// in another namespace, is not served, but the page keeps its cursors so the
// traversal reaches the members after it.
func TestCollectionProductsOmitsMembersThatNoLongerResolveWithoutEndingTheTraversal(t *testing.T) {
	f := newProductsFixture(t, 4, completeStatus)
	require.NoError(t, f.store.DeleteProduct(t.Context(), f.members[0]))
	foreign := seedProduct(t, f.store, "other", "foreign")
	_, err := f.store.(datastore.CollectionMembershipCapable).CollectionMembership().ApplyCollectionMembership(t.Context(),
		datastore.CollectionMembershipBatch{CollectionUID: f.collection.UID, Evaluation: 1, Add: []string{foreign.UID}})
	require.NoError(t, err)
	want := append([]string{}, f.members[1:]...)

	var served []string
	var after *string
	for range 10 {
		conn := f.products(t, ptr(int32(1)), nil, after, nil)
		served = append(served, edgeUIDs(t, conn)...)
		if !conn.PageInfo.HasNextPage {
			break
		}
		require.NotNil(t, conn.PageInfo.EndCursor, "an empty page still names where to continue")
		after = conn.PageInfo.EndCursor
	}
	assert.ElementsMatch(t, want, served)
}

func TestCollectionProductsFailsClosedWithoutMembershipStorage(t *testing.T) {
	f := newProductsFixture(t, 1, completeStatus)
	f.r.store = noMembershipStore{f.store}
	_, err := f.r.Collection().Products(t.Context(), &model.Collection{ID: mustEncodeNodeID(nodeKindCollection, f.collection.UID)}, nil, nil, nil, nil)
	assert.Equal(t, "SERVICE_UNAVAILABLE", gqlCode(t, err))
}

// noMembershipStore hides the optional membership capability.
type noMembershipStore struct{ datastore.Datastore }

func TestCollectionProductsSchemaContract(t *testing.T) {
	schema := productContractSchema(t)
	field := requireGraphQLField(t, schema, "Collection", "products", "CollectionProductsConnection!")
	for name, want := range map[string]string{"first": "Int", "after": "String", "last": "Int", "before": "String"} {
		require.NotNil(t, field.Arguments.ForName(name), name)
		assert.Equal(t, want, field.Arguments.ForName(name).Type.String(), name)
	}
	assert.Len(t, field.Arguments, 4, "no query argument or other selection is invented")
	requireGraphQLField(t, schema, "CollectionProductsConnection", "edges", "[ProductEdge!]!")
	requireGraphQLField(t, schema, "CollectionProductsConnection", "pageInfo", "PageInfo!")
	requireGraphQLField(t, schema, "CollectionProductsConnection", "state", "CollectionMembershipState!")
	requireGraphQLField(t, schema, "CollectionProductsConnection", "evaluation", "Int")
	requireGraphQLField(t, schema, "CollectionProductsConnection", "evaluatedGeneration", "Int")
	requireGraphQLField(t, schema, "CollectionProductsConnection", "totalCount", "Int")
	var states []string
	for _, v := range schema.Types["CollectionMembershipState"].EnumValues {
		states = append(states, v.Name)
	}
	assert.ElementsMatch(t, []string{"PENDING", "COMPLETE", "STALE", "FAILED"}, states)
}
