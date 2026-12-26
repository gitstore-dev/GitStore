// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"fmt"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	gomemdb "github.com/hashicorp/go-memdb"
)

// ownerFenceRecord marks an owner closed to new blocking attachments. memdb
// serializes write transactions, so the closed check inside an attachment's
// transaction and CloseOwner's close-then-check are totally ordered.
type ownerFenceRecord struct {
	ID string
}

func ownerFenceID(scope datastore.OwnerReferenceScope, ownerUID string) string {
	return strings.Join([]string{scope.Namespace, scope.RepositoryID, ownerUID}, "\x00")
}

func ownerFenceClosed(txn *gomemdb.Txn, scope datastore.OwnerReferenceScope, ownerUID string) (bool, error) {
	raw, err := txn.First("owner_fence", "id", ownerFenceID(scope, ownerUID))
	if err != nil {
		return false, fmt.Errorf("memdb: read owner fence: %w", err)
	}
	return raw != nil, nil
}

func (m *memdbDatastore) CloseOwner(_ context.Context, scope datastore.OwnerReferenceScope, ownerUID string) (bool, error) {
	txn := m.db.Txn(true)
	defer txn.Abort()
	if err := txn.Insert("owner_fence", &ownerFenceRecord{ID: ownerFenceID(scope, ownerUID)}); err != nil {
		return false, fmt.Errorf("memdb: close owner fence: %w", err)
	}
	blocked, err := hasBlockingOwnerDependents(txn, scope, ownerUID)
	if err != nil {
		return false, err
	}
	txn.Commit()
	return blocked, nil
}

func (m *memdbDatastore) ReleaseOwnerFence(_ context.Context, scope datastore.OwnerReferenceScope, ownerUID string) error {
	txn := m.db.Txn(true)
	defer txn.Abort()
	if _, err := txn.DeleteAll("owner_fence", "id", ownerFenceID(scope, ownerUID)); err != nil {
		return fmt.Errorf("memdb: release owner fence: %w", err)
	}
	txn.Commit()
	return nil
}
