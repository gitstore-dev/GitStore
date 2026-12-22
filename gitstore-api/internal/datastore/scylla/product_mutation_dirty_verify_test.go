// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productDirtyReaderStub struct {
	rows  map[string]*productRow
	names map[string]productClaim
	uids  map[gocql.UUID]productClaim
}

func productDirtyAuthorityKey(namespace, uid gocql.UUID, created time.Time) string {
	return namespace.String() + "/" + uid.String() + "/" + created.UTC().Format(time.RFC3339Nano)
}

func (s *productDirtyReaderStub) authority(_ context.Context, namespace, uid gocql.UUID, created time.Time) (*productRow, error) {
	return s.rows[productDirtyAuthorityKey(namespace, uid, created)], nil
}

func (s *productDirtyReaderStub) claims(_ context.Context, row *productRow) (productClaim, productClaim, error) {
	return s.names[row.NamespaceUID.String()+"/"+row.Name], s.uids[row.UID], nil
}

func TestProductDirtyReplayValidatesReassignedClaims(t *testing.T) {
	namespace, oldUID, newUID := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	record := productDirtyRecord{
		NamespaceUID: namespace.String(), ProductUID: oldUID.String(), OperationID: gocql.TimeUUID().String(),
		Created: created, Names: []string{"item"},
	}
	row := &productRow{NamespaceUID: namespace, UID: newUID, CreationTimestamp: created,
		Namespace: "shop", Name: "item", ResourceVersion: "1", NamespaceState: "ACTIVE", FenceGeneration: 1}
	row.Shard = productNamespaceShard(newUID.String())
	name := productClaim{Found: true, NamespaceUID: namespace, OwnerUID: newUID, CreationTimestamp: created,
		State: "LIVE", Generation: 1, OperationID: "new"}
	uid := productClaim{Found: true, NamespaceUID: namespace, Name: "item", CreationTimestamp: created,
		State: "LIVE", Generation: 1, OperationID: "new"}
	reader := &productDirtyReaderStub{
		rows:  map[string]*productRow{productDirtyAuthorityKey(namespace, newUID, created): row},
		names: map[string]productClaim{namespace.String() + "/item": name},
		uids:  map[gocql.UUID]productClaim{newUID: uid},
	}
	require.NoError(t, verifyProductDirtyRecord(t.Context(), reader, record),
		"a name legitimately reassigned to another Product must be checked against its current authority")
	delete(reader.rows, productDirtyAuthorityKey(namespace, newUID, created))
	require.ErrorIs(t, verifyProductDirtyRecord(t.Context(), reader, record), datastore.ErrRepairRequired)
	reader.rows[productDirtyAuthorityKey(namespace, newUID, created)] = row
	delete(reader.uids, newUID)
	require.ErrorIs(t, verifyProductDirtyRecord(t.Context(), reader, record), datastore.ErrRepairRequired)
	name.State = "RESERVED"
	reader.names[namespace.String()+"/item"] = name
	require.ErrorIs(t, verifyProductDirtyRecord(t.Context(), reader, record), datastore.ErrProjectionNotReady)
}

func TestProductDirtyReplayValidatesUIDReassignedAcrossNamespaces(t *testing.T) {
	oldNamespace, namespace, uid := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	record := productDirtyRecord{
		NamespaceUID: oldNamespace.String(), ProductUID: uid.String(), OperationID: gocql.TimeUUID().String(),
		Created: created, Names: []string{"old"},
	}
	row := &productRow{NamespaceUID: namespace, UID: uid, CreationTimestamp: created,
		Namespace: "shop", Name: "new", ResourceVersion: "1", NamespaceState: "ACTIVE", FenceGeneration: 1}
	row.Shard = productNamespaceShard(uid.String())
	reader := &productDirtyReaderStub{
		rows: map[string]*productRow{productDirtyAuthorityKey(namespace, uid, created): row},
		names: map[string]productClaim{namespace.String() + "/new": {
			Found: true, NamespaceUID: namespace, OwnerUID: uid, CreationTimestamp: created,
			State: "LIVE", Generation: 1, OperationID: "new",
		}},
		uids: map[gocql.UUID]productClaim{uid: {
			Found: true, NamespaceUID: namespace, Name: "new", CreationTimestamp: created,
			State: "LIVE", Generation: 1, OperationID: "new",
		}},
	}
	require.NoError(t, verifyProductDirtyRecord(t.Context(), reader, record))
	delete(reader.names, namespace.String()+"/new")
	require.ErrorIs(t, verifyProductDirtyRecord(t.Context(), reader, record), datastore.ErrRepairRequired)
}

func TestProductDirtyReplayRejectsMissingAuthorityOrClaim(t *testing.T) {
	namespace, uid := gocql.TimeUUID(), gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	record := productDirtyRecord{
		NamespaceUID: namespace.String(), ProductUID: uid.String(), OperationID: gocql.TimeUUID().String(),
		Created: created, Names: []string{"item"},
	}
	row := &productRow{NamespaceUID: namespace, UID: uid, CreationTimestamp: created,
		Namespace: "shop", Name: "item", ResourceVersion: "1", NamespaceState: "ACTIVE", FenceGeneration: 1}
	row.Shard = productNamespaceShard(uid.String())
	key := productDirtyAuthorityKey(namespace, uid, created)
	nameKey := namespace.String() + "/item"
	for _, missing := range []string{"authority", "name claim", "uid claim", "both claims"} {
		t.Run(missing, func(t *testing.T) {
			reader := &productDirtyReaderStub{
				rows: map[string]*productRow{key: row},
				names: map[string]productClaim{nameKey: {
					Found: true, NamespaceUID: namespace, OwnerUID: uid, CreationTimestamp: created,
					State: "LIVE", Generation: 1, OperationID: "op",
				}},
				uids: map[gocql.UUID]productClaim{uid: {
					Found: true, NamespaceUID: namespace, Name: "item", CreationTimestamp: created,
					State: "LIVE", Generation: 1, OperationID: "op",
				}},
			}
			require.NoError(t, verifyProductDirtyRecord(t.Context(), reader, record))
			switch missing {
			case "authority":
				delete(reader.rows, key)
			case "name claim":
				delete(reader.names, nameKey)
			case "uid claim":
				delete(reader.uids, uid)
			case "both claims":
				delete(reader.names, nameKey)
				delete(reader.uids, uid)
			}
			require.ErrorIs(t, verifyProductDirtyRecord(t.Context(), reader, record), datastore.ErrRepairRequired)
		})
	}
}
