// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"bytes"
	"encoding/base64"
	"encoding/json"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/google/uuid"
)

func ProductVariantBoundProductUID(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var owners []catalog.OwnerReference
	if json.Unmarshal(raw, &owners) != nil {
		return "", ErrRepairRequired
	}
	found := ""
	for _, owner := range owners {
		if owner.Kind != "Product" {
			continue
		}
		if found != "" || uuid.Validate(owner.UID) != nil {
			return "", ErrRepairRequired
		}
		found = owner.UID
	}
	return found, nil
}

type ProductVariantPage struct {
	PageResult[ProductVariant]
	NextCursor, PreviousCursor string
	ItemCursors                map[string]string
}

type ProductVariantMetadataPage struct {
	PageResult[ProductVariantMetadata]
	NextCursor, PreviousCursor string
	ItemCursors                map[string]string
}

type ProductVariantNamespaceFenceMetadata struct {
	NamespaceUID   string
	Epoch, Pending int64
	Invalid        bool
}

type ProductVariantNamespaceFencePage struct {
	Items      []ProductVariantNamespaceFenceMetadata
	NextCursor string
}

type ProductVariantNamespaceFenceRecovery struct {
	Fence     ProductVariantNamespaceFenceMetadata
	Recovered bool
	Err       error
}

type ProductVariantNamespaceFenceRecoveryPage struct {
	Items      []ProductVariantNamespaceFenceRecovery
	NextCursor string
}

type ProductVariantCursorScope struct {
	Namespace, NamespaceUID, Kind, Parent string
}

type productVariantCursor struct {
	Version  int
	Scope    ProductVariantCursorScope
	Position PageCursor
}

func EncodeProductVariantCursor(scope ProductVariantCursorScope, position PageCursor) string {
	raw, _ := json.Marshal(productVariantCursor{Version: 1, Scope: scope, Position: position})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func DecodeProductVariantCursor(scope ProductVariantCursorScope, encoded string) (PageCursor, error) {
	if len(encoded) > 2048 {
		return PageCursor{}, ErrInvalidArgument
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || !json.Valid(raw) {
		return PageCursor{}, ErrInvalidArgument
	}
	var cursor productVariantCursor
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cursor) != nil || cursor.Version != 1 || cursor.Scope != scope || uuid.Validate(cursor.Position.ID) != nil {
		return PageCursor{}, ErrInvalidArgument
	}
	return cursor.Position, nil
}

func (p PageParams) BoundedProductVariantPage() (PageParams, error) {
	if (p.First > 0 && p.Last > 0) || (p.After != "" && p.Before != "") ||
		(p.Last > 0 && p.After != "") || (p.Before != "" && p.Last == 0) {
		return PageParams{}, ErrInvalidArgument
	}
	return p.BoundedProductPage()
}
