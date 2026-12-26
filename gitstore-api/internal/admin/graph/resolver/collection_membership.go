// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"fmt"

	"github.com/vektah/gqlparser/v2/gqlerror"
)

// collectionMembershipNotFound is returned for a missing Collection and for a
// stale UID: a recreated Collection has a new UID, so a controller holding the
// old one cannot read or write rows of the new one.
func collectionMembershipNotFound(namespace, name, uid string) error {
	return &gqlerror.Error{
		Message:    fmt.Sprintf("Collection %s/%s with uid %s not found", namespace, name, uid),
		Extensions: map[string]any{"code": "NOT_FOUND"},
	}
}
