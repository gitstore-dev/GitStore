// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProductListingCapacityDataset(t *testing.T) {
	phase := os.Getenv("PRODUCT_CAPACITY_DATASET_PHASE")
	if phase == "" {
		t.Skip("Product listing capacity dataset verification is opt-in")
	}
	require.Contains(t, []string{"before", "after"}, phase)

	mode, err := parseCapacityMode(os.Getenv("MODE"))
	require.NoError(t, err)
	require.Equal(t, capacityModeProduction, mode)

	evidenceDir := os.Getenv("CAPACITY_EVIDENCE_DIR")
	require.True(t, filepath.IsAbs(evidenceDir))
	runID := os.Getenv("CAPACITY_RUN_ID")
	require.NotEmpty(t, runID)
	token := os.Getenv("CAPACITY_TOKEN")
	require.NotEmpty(t, token)

	client := &http.Client{Timeout: 20 * time.Second}
	defer client.CloseIdleConnections()
	observation, err := verifySecretCapacityDataset(t.Context(), client,
		[]string{os.Getenv("PRODUCT_CAPACITY_API_A"), os.Getenv("PRODUCT_CAPACITY_API_B")},
		token, os.Getenv("PRODUCT_CAPACITY_NAMESPACE"),
		os.Getenv("PRODUCT_CAPACITY_DATASET_MANIFEST"), secretCapacityDatasetMaxPageSize, mode)
	require.NoError(t, err)
	observation.RunID = runID
	observation.Proof.CompletedBeforeLoad = phase == "before"

	data, err := json.MarshalIndent(observation, "", "  ")
	require.NoError(t, err)
	path := filepath.Join(evidenceDir, "product-listing-dataset-"+phase+".json")
	writeProductListingEvidence(t, path, data)
	index, err := json.Marshal(observation.PageIdentityIndex)
	require.NoError(t, err)
	require.NotEmpty(t, observation.PageIdentityIndexSHA256)
	require.LessOrEqual(t, len(index), secretCapacityExpectedIndexMaxSize)
	writeProductListingEvidence(t, filepath.Join(evidenceDir, "product-listing-page-index-"+phase+".json"), index)
}

func writeProductListingEvidence(t *testing.T, path string, data []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	require.NoError(t, err)
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	require.NoError(t, writeErr)
	require.NoError(t, closeErr)
}

func TestProductListingVerifierRejectsHealthOnlyBackendBindings(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required for the shell verifier")
	}
	dir := t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0600))
	}
	index, err := json.Marshal([]secretCapacityExpectedPage{{Namespace: "fixture", Count: 1}})
	require.NoError(t, err)
	sum := sha256.Sum256(index)
	digest := strings.Repeat("a", 64)
	proof := secretCapacityDatasetProof{Rows: 5000000, PageLimit: 250, Pages: 1, CompletedBeforeLoad: true}
	replica := secretCapacityDatasetReplica{Rows: proof.Rows, Pages: 1, MaxPageRows: 250, SetDigest: digest}
	observation := secretCapacityDatasetObservations{
		Mode: capacityModeProduction, Proof: proof, ManifestSHA256: digest, SetDigest: digest,
		PageIdentityIndexSHA256: hex.EncodeToString(sum[:]),
		Replicas:                []secretCapacityDatasetReplica{replica, replica},
	}
	before, err := json.Marshal(observation)
	require.NoError(t, err)
	observation.Proof.CompletedBeforeLoad = false
	after, err := json.Marshal(observation)
	require.NoError(t, err)
	write("product-listing-dataset-before.json", before)
	write("product-listing-dataset-after.json", after)
	write("product-listing-page-index-before.json", index)
	write("product-listing-page-index-after.json", index)
	write("api-processes.json", []byte(`[{"Id":"a","Name":"/api-a","NetworkSettings":{"Networks":{"n":{"IPAddress":"10.0.0.1"}}}},{"Id":"b","Name":"/api-b","NetworkSettings":{"Networks":{"n":{"IPAddress":"10.0.0.2"}}}}]`))
	write("api-endpoint-bindings.json", []byte(`{"schemaVersion":1,"endpointBackends":[{"endpointIndex":1,"containerId":"a","containerName":"api-a","peerIP":"10.0.0.1","bindingMethod":"container-network-ip"},{"endpointIndex":2,"containerId":"b","containerName":"api-b","peerIP":"10.0.0.2","bindingMethod":"container-network-ip"}]}`))
	write("api-process-identities.json", []byte(`{"schemaVersion":1,"identities":[]}`))
	write("summary.json", []byte(`{"metrics":{"http_reqs":{"count":36000},"product_listing_requests":{"count":36000},"product_listing_valid_pages":{"count":36000},"product_listing_requests_api_a":{"count":18000},"product_listing_requests_api_b":{"count":18000},"product_listing_request_error_rate":{"values":{"rate":0}},"product_listing_request_error_rate_api_a":{"values":{"rate":0}},"product_listing_request_error_rate_api_b":{"values":{"rate":0}},"product_listing_page_correctness":{"values":{"rate":1}},"product_listing_unknown_page_cursor":{"values":{"count":0}},"product_listing_page_size_saturation":{"values":{"count":0}},"product_listing_rows":{"values":{"count":36000}},"dropped_iterations":{"value":0},"http_req_failed":{"value":0},"http_req_duration":{"values":{"p(95)":1,"p(99)":1}},"http_req_duration{replica:0}":{"values":{"p(95)":1,"p(99)":1}},"http_req_duration{replica:1}":{"values":{"p(95)":1,"p(99)":1}},"http_req_failed{replica:0}":{"values":{"rate":0}},"http_req_failed{replica:1}":{"values":{"rate":0}}}}`))
	goMock := filepath.Join(dir, "go")
	require.NoError(t, os.WriteFile(goMock, []byte("#!/bin/sh\nexit 0\n"), 0700))
	cmd := exec.Command("bash", "../capacity/verifiers/product-listing.sh", dir)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	require.Error(t, err, "%s", output)
	require.Contains(t, string(output), "post-load process identities are missing or collapsed")
	require.NoFileExists(t, filepath.Join(dir, "product-listing-verifier.json"))
}

func TestProductListingCapacityRejectsPreservedManifestWithoutUID(t *testing.T) {
	manifest := `{"namespace":"retained","name":"product-1","title":"Product","revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","acknowledged":true}` + "\n"
	path := filepath.Join(t.TempDir(), "preserved-products.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0600))

	_, err := readSecretCapacityAcknowledgments(t.Context(), path, "retained")
	require.ErrorContains(t, err, "immutable UID")
	require.ErrorContains(t, err, "retained dataset")
	require.ErrorContains(t, err, "refusing to reseed")
}

func TestProductListingCapacityRejectsDuplicateManifestUID(t *testing.T) {
	rows := []secretCapacityProductAcknowledgment{
		{Namespace: "dataset", Name: "product-1", UID: "uid-1", Title: "First", Revision: strings.Repeat("a", 40), Acknowledged: true},
		{Namespace: "dataset", Name: "product-2", UID: "uid-1", Title: "Second", Revision: strings.Repeat("b", 40), Acknowledged: true},
	}
	path := writeProductListingUIDManifest(t, rows)

	_, err := readSecretCapacityAcknowledgments(t.Context(), path, "dataset")
	require.ErrorContains(t, err, "duplicate immutable UID")
}

func TestProductListingCapacityRequiresUniqueAPIUIDsAndComparesUIDIdentity(t *testing.T) {
	manifestRows := []secretCapacityProductAcknowledgment{
		{Namespace: "dataset", Name: "product-1", UID: "uid-1", Title: "First", Revision: strings.Repeat("a", 40), Acknowledged: true},
		{Namespace: "dataset", Name: "product-2", UID: "uid-2", Title: "Second", Revision: strings.Repeat("b", 40), Acknowledged: true},
	}
	for _, test := range []struct {
		name        string
		apiRows     []secretCapacityProductAcknowledgment
		wantErrText string
		wantIndex   bool
	}{
		{
			name:      "builds acknowledged page identity index",
			apiRows:   manifestRows,
			wantIndex: true,
		},
		{
			name:        "replacement UID",
			apiRows:     []secretCapacityProductAcknowledgment{manifestRows[0], {Namespace: "dataset", Name: "product-2", UID: "replacement-uid", Title: "Second", Revision: strings.Repeat("b", 40)}},
			wantErrText: "identity digest differs",
		},
		{
			name:        "duplicate API UID",
			apiRows:     []secretCapacityProductAcknowledgment{manifestRows[0], {Namespace: "dataset", Name: "product-2", UID: "uid-1", Title: "Second", Revision: strings.Repeat("b", 40)}},
			wantErrText: "duplicate immutable Product UID",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeProductListingUIDManifest(t, manifestRows)
			handler := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				var input struct {
					Query     string `json:"query"`
					Variables struct {
						Namespace string `json:"namespace"`
						First     int    `json:"first"`
					} `json:"variables"`
				}
				if json.NewDecoder(request.Body).Decode(&input) != nil ||
					input.Variables.Namespace != "dataset" || input.Variables.First != 2 ||
					!strings.Contains(input.Query, "uid") {
					http.Error(w, "invalid Product UID query", http.StatusBadRequest)
					return
				}
				edges := make([]map[string]any, 0, len(test.apiRows))
				for i, row := range test.apiRows {
					edges = append(edges, map[string]any{
						"cursor": "cursor-" + strconv.Itoa(i+1),
						"node": map[string]any{
							"metadata": map[string]string{
								"namespace": row.Namespace,
								"name":      row.Name,
								"uid":       row.UID,
								"revision":  row.Revision,
							},
							"spec": map[string]string{"title": row.Title},
						},
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"products": map[string]any{
					"edges":    edges,
					"pageInfo": map[string]any{"hasNextPage": false, "endCursor": "cursor-2"},
				}}})
			})
			apiA, apiB := httptest.NewServer(handler), httptest.NewServer(handler)
			defer apiA.Close()
			defer apiB.Close()

			observation, err := verifySecretCapacityDataset(t.Context(), apiA.Client(), []string{apiA.URL, apiB.URL},
				"token", "dataset", path, 2, capacityModeDiagnostic)
			if test.wantIndex {
				require.NoError(t, err)
				require.Len(t, observation.PageIdentityIndex, 1)
				page := observation.PageIdentityIndex[0]
				require.Equal(t, "dataset", page.Namespace)
				require.Equal(t, secretCapacityPageLookupKey("dataset", ""), page.LookupKey)
				require.Equal(t, 2, page.Count)
				require.False(t, page.HasNextPage)
				require.Equal(t, secretCapacityCursorHash("cursor-2"), page.EndCursorSHA256)
				require.Equal(t, "195d0b7510f9bab3d97377b0c9446b84ace49f0fc69c9e50b8a8a723315d5522",
					page.IdentityCursorDigest)
				encoded, marshalErr := json.Marshal(observation.PageIdentityIndex)
				require.NoError(t, marshalErr)
				digest := sha256.Sum256(encoded)
				require.Equal(t, hex.EncodeToString(digest[:]), observation.PageIdentityIndexSHA256)
				return
			}
			require.ErrorContains(t, err, test.wantErrText)
		})
	}
}

func TestProductListingCapacityRequiresMatchingPageIdentityIndexesAcrossReplicas(t *testing.T) {
	rows := []secretCapacityProductAcknowledgment{
		{Namespace: "dataset", Name: "product-1", UID: "uid-1", Title: "First", Revision: strings.Repeat("a", 40), Acknowledged: true},
		{Namespace: "dataset", Name: "product-2", UID: "uid-2", Title: "Second", Revision: strings.Repeat("b", 40), Acknowledged: true},
	}
	path := writeProductListingUIDManifest(t, rows)
	handler := func(cursorPrefix string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			var input struct {
				Variables struct {
					Namespace string `json:"namespace"`
					First     int    `json:"first"`
				} `json:"variables"`
			}
			if json.NewDecoder(request.Body).Decode(&input) != nil ||
				input.Variables.Namespace != "dataset" || input.Variables.First != 2 {
				http.Error(w, "invalid Product page request", http.StatusBadRequest)
				return
			}
			edges := make([]map[string]any, 0, len(rows))
			for i, row := range rows {
				cursor := cursorPrefix + "-" + strconv.Itoa(i+1)
				edges = append(edges, map[string]any{
					"cursor": cursor,
					"node": map[string]any{
						"metadata": map[string]string{
							"namespace": row.Namespace,
							"name":      row.Name,
							"uid":       row.UID,
							"revision":  row.Revision,
						},
						"spec": map[string]string{"title": row.Title},
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"products": map[string]any{
				"edges":    edges,
				"pageInfo": map[string]any{"hasNextPage": false, "endCursor": cursorPrefix + "-2"},
			}}})
		})
	}
	apiA, apiB := httptest.NewServer(handler("api-a")), httptest.NewServer(handler("api-b"))
	defer apiA.Close()
	defer apiB.Close()

	_, err := verifySecretCapacityDataset(t.Context(), apiA.Client(), []string{apiA.URL, apiB.URL},
		"token", "dataset", path, 2, capacityModeDiagnostic)
	require.ErrorContains(t, err, "API replicas have different page identity indexes")
}

func TestProductListingCapacityBuildsExactMultiPageIdentityIndex(t *testing.T) {
	fixture, err := os.ReadFile("../capacity/fixtures/product-cursor-64.txt")
	require.NoError(t, err)
	cursor2 := strings.TrimSpace(string(fixture))
	require.Greater(t, len(cursor2), 4096)
	require.LessOrEqual(t, len(cursor2), secretCapacityProductCursorMaxSize)
	require.Equal(t, "204a2e9ec11656481742fceeecbcee9ad9e84facc574010a2a002f9ebcdbf26c", secretCapacityCursorHash(cursor2))
	require.Equal(t, "6e61e74c7d51edc8b7ae987b4447a6325a8c46c48de9134229698768fc5dbe1d", secretCapacityPageLookupKey("dataset", cursor2))
	rows := make([]secretCapacityProductAcknowledgment, 5)
	for i := range rows {
		rows[i] = secretCapacityProductAcknowledgment{
			Namespace: "dataset", Name: "product-" + strconv.Itoa(i+1),
			UID: "uid-" + strconv.Itoa(i+1), Title: "Product",
			Revision: strings.Repeat("a", 40), Acknowledged: true,
		}
	}
	path := writeProductListingUIDManifest(t, rows)
	handler := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var input struct {
			Variables struct {
				Namespace string `json:"namespace"`
				First     int    `json:"first"`
				After     string `json:"after"`
			} `json:"variables"`
		}
		if json.NewDecoder(request.Body).Decode(&input) != nil ||
			input.Variables.Namespace != "dataset" || input.Variables.First != 2 {
			http.Error(w, "invalid Product page request", http.StatusBadRequest)
			return
		}
		start := 0
		switch input.Variables.After {
		case "":
		case cursor2:
			start = 2
		case "cursor-4":
			start = 4
		default:
			http.Error(w, "unknown Product cursor", http.StatusBadRequest)
			return
		}
		end := min(start+input.Variables.First, len(rows))
		edges := make([]map[string]any, 0, end-start)
		for i := start; i < end; i++ {
			cursor := "cursor-" + strconv.Itoa(i+1)
			if i == 1 {
				cursor = cursor2
			}
			row := rows[i]
			edges = append(edges, map[string]any{
				"cursor": cursor,
				"node": map[string]any{
					"metadata": map[string]string{
						"namespace": row.Namespace,
						"name":      row.Name,
						"uid":       row.UID,
						"revision":  row.Revision,
					},
					"spec": map[string]string{"title": row.Title},
				},
			})
		}
		endCursor := "cursor-" + strconv.Itoa(end)
		if end == 2 {
			endCursor = cursor2
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"products": map[string]any{
			"edges": edges,
			"pageInfo": map[string]any{
				"hasNextPage": end < len(rows),
				"endCursor":   endCursor,
			},
		}}})
	})
	apiA, apiB := httptest.NewServer(handler), httptest.NewServer(handler)
	defer apiA.Close()
	defer apiB.Close()

	observation, err := verifySecretCapacityDataset(t.Context(), apiA.Client(), []string{apiA.URL, apiB.URL},
		"token", "dataset", path, 2, capacityModeDiagnostic)
	require.NoError(t, err)
	require.EqualValues(t, 3, observation.Proof.Pages)
	require.Len(t, observation.PageIdentityIndex, 3)
	byCursor := make(map[string]secretCapacityExpectedPage, len(observation.PageIdentityIndex))
	for _, page := range observation.PageIdentityIndex {
		byCursor[page.LookupKey] = page
	}
	first, second, third := byCursor[secretCapacityPageLookupKey("dataset", "")], byCursor[secretCapacityPageLookupKey("dataset", cursor2)], byCursor[secretCapacityPageLookupKey("dataset", "cursor-4")]
	require.Equal(t, 2, first.Count)
	require.True(t, first.HasNextPage)
	require.Equal(t, secretCapacityCursorHash(cursor2), first.EndCursorSHA256)
	require.Equal(t, 2, second.Count)
	require.True(t, second.HasNextPage)
	require.Equal(t, secretCapacityCursorHash("cursor-4"), second.EndCursorSHA256)
	require.Equal(t, 1, third.Count)
	require.False(t, third.HasNextPage)
	require.Equal(t, secretCapacityCursorHash("cursor-5"), third.EndCursorSHA256)
}

func TestProductListingCapacityCompactIndexFitsFiveMillionProducts(t *testing.T) {
	fixture, err := os.ReadFile("../capacity/fixtures/product-cursor-64.txt")
	require.NoError(t, err)
	cursor := strings.TrimSpace(string(fixture))
	pages := make([]secretCapacityExpectedPage, 20_000)
	namespace := strings.Repeat("n", 253)
	for i := range pages {
		pages[i] = secretCapacityExpectedPage{
			Namespace: namespace, LookupKey: secretCapacityPageLookupKey(namespace, cursor+strconv.Itoa(i)),
			IdentityCursorDigest: secretCapacityCursorHash("page" + strconv.Itoa(i)),
			Count:                250, HasNextPage: i != len(pages)-1, EndCursorSHA256: secretCapacityCursorHash(cursor),
		}
	}
	encoded, err := json.Marshal(pages)
	require.NoError(t, err)
	require.LessOrEqual(t, len(encoded), secretCapacityExpectedIndexMaxSize)
	require.NotContains(t, string(encoded), cursor)
}

func writeProductListingUIDManifest(t *testing.T, rows []secretCapacityProductAcknowledgment) string {
	t.Helper()
	var manifest []byte
	for _, row := range rows {
		data, err := json.Marshal(row)
		require.NoError(t, err)
		manifest = append(manifest, data...)
		manifest = append(manifest, '\n')
	}
	path := filepath.Join(t.TempDir(), "acknowledged-products.jsonl")
	require.NoError(t, os.WriteFile(path, manifest, 0600))
	return path
}
