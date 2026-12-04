// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/storefront/graph/generated"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func TestStorefrontDecoderHasClosedKinds(t *testing.T) {
	for _, kind := range []string{"Product", "ProductVariant", "Repository", "StorefrontProduct", "Unknown"} {
		t.Run(kind, func(t *testing.T) {
			id := base64.StdEncoding.EncodeToString([]byte("gid://GitStore/" + kind + "/stable-uid"))
			uid, err := DecodeNodeID(id)
			if kind == "StorefrontProduct" {
				require.NoError(t, err)
				require.Equal(t, "stable-uid", uid)
			} else {
				var structured *gqlerror.Error
				require.ErrorAs(t, err, &structured)
				require.Equal(t, "NOT_FOUND", structured.Extensions["code"])
			}
		})
	}
	_, err := DecodeNodeID("malformed")
	var structured *gqlerror.Error
	require.ErrorAs(t, err, &structured)
	require.Equal(t, "BAD_USER_INPUT", structured.Extensions["code"])
	r := (&Resolver{}).Query()
	value, err := r.Node(context.Background(), base64.StdEncoding.EncodeToString([]byte("gid://GitStore/StorefrontProduct/stable-uid")))
	require.Nil(t, value)
	require.Error(t, err, "identity-only schema cannot produce a fake publication read")
}

// The public schema exposes no ProductVariant type, management/watch/status
// surface or Admin-ID kind: variants are an Admin-only management resource.
func TestStorefrontSchemaExposesNoVariantManagementSurface(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	forbidden := []string{"variant", "watch", "status", "finalizer", "ownerreference", "resourceversion",
		"deletiontimestamp", "completedeletion", "purge", "clientmutationid"}
	for name, def := range schema.Types {
		if strings.HasPrefix(name, "__") {
			continue
		}
		require.NotContains(t, strings.ToLower(name), "variant", "type %s", name)
		for _, field := range def.Fields {
			lower := strings.ToLower(field.Name)
			for _, word := range forbidden {
				require.NotContains(t, lower, word, "field %s.%s", name, field.Name)
			}
		}
	}
	for _, root := range []string{"Mutation", "Subscription"} {
		if def := schema.Types[root]; def != nil {
			for _, field := range def.Fields {
				t.Fatalf("storefront %s exposes management field %s", root, field.Name)
			}
		}
	}
}
