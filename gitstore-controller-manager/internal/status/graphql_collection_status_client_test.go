// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package status_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

func collectionTestPatch() *status.StatusPatch {
	gen := int64(2)
	return &status.StatusPatch{
		ResourceVersion: "1", ObservedGeneration: &gen,
		Conditions: []*status.Condition{{Type: "MembersResolved", Status: "TRUE", ObservedGeneration: gen,
			LastTransitionTime: time.Now(), Reason: "Evaluated"}},
		Resolved: json.RawMessage(`{"memberCount":3}`),
	}
}

func TestCollectionApply_SendsUpdateCollectionStatusMutation(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"updateCollectionStatus":{"collection":{"metadata":{"resourceVersion":"2"}}}}}`))
	}))
	defer srv.Close()

	sc := status.NewGraphQLCollectionStatusClient(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("t")))
	key := types.WorkItemKey{Kind: "CollectionMembership", Namespace: "acme", Name: "summer"}
	if err := sc.Apply(context.Background(), key, collectionTestPatch()); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	input := body["variables"].(map[string]any)["input"].(map[string]any)
	if input["name"] != "summer" || input["namespace"] != "acme" || input["resourceVersion"] != "1" {
		t.Errorf("input identity = %+v", input)
	}
	if resolved, _ := input["resolved"].(map[string]any); resolved["memberCount"] != float64(3) {
		t.Errorf("resolved = %+v, want memberCount 3", input["resolved"])
	}
}

func TestCollectionApply_ErrorsMapToTypedErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want error
	}{
		"conflict": {`{"data":null,"errors":[{"message":"conflict","extensions":{"code":"RESOURCE_VERSION_CONFLICT","resourceVersion":"5"}}]}`, types.ErrConflict},
		"notfound": {`{"errors":[{"message":"Collection acme/summer not found","extensions":{"code":"NOT_FOUND"}}]}`, types.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			sc := status.NewGraphQLCollectionStatusClient(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("t")))
			err := sc.Apply(context.Background(), types.WorkItemKey{Namespace: "acme", Name: "summer"}, collectionTestPatch())
			if !errors.Is(err, tc.want) {
				t.Fatalf("Apply err = %v, want %v", err, tc.want)
			}
		})
	}
}
