// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const productCursorKeyID = "product-listing-cursor-key-v1"

var _ datastore.ProductCursorKeyProvider = (*scyllaDatastore)(nil)

func decodeCategoryProductPosition(cursor string) (*categoryProductRow, error) {
	position, err := datastore.DecodeCategoryProductPosition(cursor)
	if err != nil || position.Inclusive {
		return nil, datastore.ErrInvalidArgument
	}
	id, token, physical := strings.Cut(position.ID, "|")
	uid, err := gocql.ParseUUID(id)
	if err != nil || !physical {
		return nil, datastore.ErrInvalidArgument
	}
	row := &categoryProductRow{CreationTimestamp: position.CreatedAt, ProductUID: uid, ScopeToken: token, physicalCursor: true}
	return row, nil
}

// Cursor-only rows use State to carry seek mode; hydrated rows use real states.
const cursorInclusiveState = "CURSOR_INCLUSIVE"

func categoryProductPageCursor(row categoryProductRow) *datastore.PageCursor {
	return &datastore.PageCursor{
		CreatedAt: row.CreationTimestamp,
		ID:        row.ProductUID.String() + "|" + row.ScopeToken,
	}
}

// ProductCursorKey stores a dedicated random key in the active keyspace so all
// API replicas can verify the same cursors without per-process configuration.
func (s *scyllaDatastore) ProductCursorKey(ctx context.Context) ([]byte, error) {
	read := func() ([]byte, error) {
		var key []byte
		err := s.session.Session.Query(
			"SELECT cursor_key FROM admission_discovery_states_by_id WHERE id=?", productCursorKeyID,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&key)
		return key, err
	}
	key, err := read()
	if errors.Is(err, gocql.ErrNotFound) {
		candidate := make([]byte, 32)
		if _, err = rand.Read(candidate); err != nil {
			return nil, fmt.Errorf("%w: %v", datastore.ErrProductCursorKeyUnavailable, err)
		}
		_, err = s.session.Session.Query(
			"INSERT INTO admission_discovery_states_by_id(id,cursor_key) VALUES(?,?) IF NOT EXISTS",
			productCursorKeyID, candidate,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err == nil {
			key, err = read()
		}
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", datastore.ErrProductCursorKeyUnavailable, err)
	}
	if len(key) != 32 {
		return nil, datastore.ErrProductCursorKeyUnavailable
	}
	return key, nil
}

func productListingCursorScope(namespaceUID string) datastore.ProductCursorScope {
	return datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration,
		NamespaceUID:     namespaceUID,
	}
}

func productListingCursorPositions(created time.Time, uid string) []datastore.ProductShardPosition {
	positions := make([]datastore.ProductShardPosition, datastore.ProductCursorShardCount)
	for shard := range positions {
		positions[shard] = datastore.ProductShardPosition{Shard: uint8(shard), CreationTimestamp: created, UID: uid}
	}
	return positions
}

func decodeProductListingCursor(codec *datastore.ProductCursorCodec, cursor string, scope datastore.ProductCursorScope) (*categoryProductRow, error) {
	positions, err := codec.Decode(cursor, scope)
	if err != nil || len(positions) != productNamespaceShardCount {
		return nil, fmt.Errorf("%w: invalid Product page cursor", datastore.ErrInvalidArgument)
	}
	first := positions[0]
	for shard, position := range positions {
		if int(position.Shard) != shard || !position.CreationTimestamp.Equal(first.CreationTimestamp) || position.UID != first.UID || position.Inclusive != first.Inclusive {
			return nil, fmt.Errorf("%w: inconsistent Product page cursor", datastore.ErrInvalidArgument)
		}
	}
	uid, err := gocql.ParseUUID(first.UID)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid Product page cursor", datastore.ErrInvalidArgument)
	}
	row := &categoryProductRow{CreationTimestamp: first.CreationTimestamp, ProductUID: uid}
	if first.Inclusive {
		row.State = cursorInclusiveState
	}
	return row, nil
}

type productListingBounds struct {
	after, before *categoryProductRow
}

func decodeProductListingBounds(codec *datastore.ProductCursorCodec, namespaceUID string, page datastore.PageParams) (productListingBounds, error) {
	var bounds productListingBounds
	for _, bound := range []struct {
		cursor string
		dest   **categoryProductRow
	}{
		{page.After, &bounds.after},
		{page.Before, &bounds.before},
	} {
		if bound.cursor == "" {
			continue
		}
		position, err := decodeProductListingCursor(codec, bound.cursor, productListingCursorScope(namespaceUID))
		if err != nil {
			return productListingBounds{}, err
		}
		*bound.dest = position
	}
	return bounds, nil
}

func (bounds productListingBounds) empty() bool {
	if bounds.after == nil || bounds.before == nil {
		return false
	}
	if categoryProductRowBefore(*bounds.before, *bounds.after) {
		return false
	}
	return !bounds.after.CreationTimestamp.Equal(bounds.before.CreationTimestamp) ||
		bounds.after.ProductUID != bounds.before.ProductUID ||
		bounds.after.State != cursorInclusiveState || bounds.before.State != cursorInclusiveState
}

// A refill tightens only the traversal side; the opposite window bound survives.
func (bounds productListingBounds) appendCQL(statement string, args []any, position *categoryProductRow, backward bool) (string, []any) {
	if position != nil {
		if backward {
			if bounds.before == nil || categoryProductRowBefore(*bounds.before, *position) ||
				(bounds.before.State == cursorInclusiveState && bounds.before.CreationTimestamp.Equal(position.CreationTimestamp) && bounds.before.ProductUID == position.ProductUID) {
				bounds.before = position
			}
		} else if bounds.after == nil || categoryProductRowBefore(*position, *bounds.after) ||
			(bounds.after.State == cursorInclusiveState && bounds.after.CreationTimestamp.Equal(position.CreationTimestamp) && bounds.after.ProductUID == position.ProductUID) {
			bounds.after = position
		}
	}
	for _, bound := range []struct {
		position *categoryProductRow
		relation string
	}{{bounds.after, "<"}, {bounds.before, ">"}} {
		if bound.position != nil {
			relation := bound.relation
			if bound.position.State == cursorInclusiveState {
				relation += "="
			}
			statement += " AND (creation_timestamp,uid) " + relation + " (?,?)"
			args = append(args, bound.position.CreationTimestamp, bound.position.ProductUID)
		}
	}
	return statement, args
}

func inclusiveProductListingBound(bound *categoryProductRow, _ bool) *datastore.PageCursor {
	return &datastore.PageCursor{CreatedAt: bound.CreationTimestamp, ID: bound.ProductUID.String(), Inclusive: bound.State != cursorInclusiveState}
}

func productListingPageResult(
	ctx context.Context, items []*datastore.Product, page datastore.PageParams, bounds productListingBounds,
	exists func(context.Context, *categoryProductRow, string) (bool, error),
) (*datastore.PageResult[datastore.Product], error) {
	// buildPageResult's cursor-presence flags do not account for deleted bounds.
	result := buildPageResult(items, page.Limit(), datastore.PageParams{First: page.First, Last: page.Last})
	for _, probe := range []struct {
		position *categoryProductRow
		relation string
		flag     *bool
	}{
		{bounds.after, ">=", &result.HasPrevious},
		{bounds.before, "<=", &result.HasNext},
	} {
		if probe.position == nil || (probe.relation == "<=" && page.Last == 0) || *probe.flag {
			continue
		}
		relation := probe.relation
		if probe.position.State == cursorInclusiveState {
			relation = strings.TrimSuffix(relation, "=")
		}
		found, err := exists(ctx, probe.position, relation)
		if err != nil {
			return nil, err
		}
		*probe.flag = found
	}
	if len(result.Items) > 0 {
		first, last := result.Items[0], result.Items[len(result.Items)-1]
		result.StartCursor = &datastore.PageCursor{CreatedAt: first.CreationTimestamp, ID: first.UID}
		result.EndCursor = &datastore.PageCursor{CreatedAt: last.CreationTimestamp, ID: last.UID}
	} else {
		if result.HasPrevious && bounds.after != nil {
			result.StartCursor = inclusiveProductListingBound(bounds.after, true)
		}
		if result.HasNext && bounds.before != nil {
			result.EndCursor = inclusiveProductListingBound(bounds.before, false)
		}
	}
	if (result.HasPrevious && result.StartCursor == nil) || (result.HasNext && result.EndCursor == nil) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
