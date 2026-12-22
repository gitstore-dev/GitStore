// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOwnedUserDirectoryPreviousBaselineIsRejectedWithoutDataLoss(t *testing.T) {
	r := startDirectoryTestRuntime(t, true)
	const baseline = "e9cbe2d7b22d9ca62be52bde64f20fa891a625a3"
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	source := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		command := exec.CommandContext(ctx, args[0], args[1:]...)
		command.Dir = dir
		command.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "build exact rollout baseline: %s", output)
	}
	archive := filepath.Join(t.TempDir(), "baseline.tar")
	run(root, "git", "archive", "--format=tar", "--output="+archive, baseline)
	run(source, "tar", "-xf", archive)
	r.initialAPIBinary = filepath.Join(t.TempDir(), "baseline-api")
	run(filepath.Join(source, "gitstore-api"), "go", "build", "-o", r.initialAPIBinary, "./cmd/server")
	operator := r.createHuman(t, "staff", "operator", "operator@example.test")
	status, _ := r.request(t, http.MethodPatch, "/admin/identities/"+operator.ID, []map[string]any{
		{"op": "add", "path": "/verifiable_addresses", "value": []map[string]any{
			{"value": operator.Traits["email"], "verified": true, "via": "email", "status": "completed"},
		}},
		{"op": "add", "path": "/metadata_admin/setup_complete", "value": true},
	})
	require.Equal(t, http.StatusOK, status)
	apis, token := r.startAPIs(t, operator.ID, true)
	operatorToken := token(operator.ID)
	started := func(name string) string {
		t.Helper()
		return strings.TrimSpace(r.command(t, nil, "inspect", "--format", "{{.State.StartedAt}}", name))
	}
	gitName := "gitstore-userdir-git-" + r.owner[:12]
	gitStarted, secondStarted := started(gitName), started(apis[1].name)
	scylla := "gitstore-userdir-scylla-" + r.owner[:12]
	history := func() string {
		t.Helper()
		return r.command(t, nil, "exec", scylla, "cqlsh", "-e",
			"SELECT name, checksum, done, start_time, end_time FROM gitstore.gocqlx_migrate;")
	}
	initialHistory := history()
	require.NotContains(t, initialHistory, "013_service_account_cdc.cql")
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	publicDER, err := x509.MarshalPKIXPublicKey(public)
	require.NoError(t, err)
	privateDER, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	key := secretCapacityOwnedKey{ID: "owned-rollout",
		Public:  string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})),
		Private: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}))}
	create := fmt.Sprintf(`mutation{createServiceAccount(input:{metadata:{name:"owned-ci-bot"},
		publicKeys:[{kid:%q,algorithm:"Ed25519",publicKeyPEM:%q}]}){serviceAccount{metadata{uid}}}}`, key.ID, key.Public)
	result := r.graphql(t, apis[0], operatorToken, create)
	require.Empty(t, result.Errors)
	var created struct {
		ServiceAccount struct {
			Metadata struct{ UID string } `json:"metadata"`
		} `json:"serviceAccount"`
	}
	require.NoError(t, json.Unmarshal(result.Data["createServiceAccount"], &created))
	uid := created.ServiceAccount.Metadata.UID
	require.NotEmpty(t, uid)
	fixture := secretCapacityOwnedFixture{Name: "owned-ci-bot", UID: uid}
	issue := `mutation{issueServiceAccountToken(input:{metadata:{name:"owned-ci-bot"},
		spec:{expirationSeconds:300}}){tokenRequest{status{token}}}}`
	issueWithAssertion := func(api directoryAPI) directoryGraphQLResponse {
		t.Helper()
		assertion, err := fixture.assertion(key, fixture.Name)
		require.NoError(t, err)
		return r.graphql(t, api, assertion, issue)
	}
	for _, api := range apis {
		require.Empty(t, issueWithAssertion(api).Errors, "both old APIs must read the enrolled source")
	}
	require.NoError(t, os.Rename(r.currentAPIBinary, apis[0].binaryFile))
	require.Equal(t, r.owner, strings.TrimSpace(r.command(t, nil, "inspect", "--format",
		`{{index .Config.Labels "dev.gitstore.test_owner"}}`, apis[0].name)))
	r.command(t, nil, "restart", "--time", "5", apis[0].name)
	require.Eventually(t, func() bool {
		return strings.TrimSpace(r.command(t, nil, "inspect", "--format", "{{.State.Status}}", apis[0].name)) == "exited"
	}, 30*time.Second, 100*time.Millisecond, "incompatible replacement must refuse startup")
	require.Contains(t, r.command(t, nil, "logs", "--tail", "30", apis[0].name), "checksum changed")
	require.Equal(t, initialHistory, history(), "refused migration must not rewrite the ledger")
	require.Empty(t, issueWithAssertion(apis[1]).Errors, "the old peer must retain the enrolled identity")
	require.Equal(t, secondStarted, started(apis[1].name))
	require.Equal(t, gitStarted, started(gitName))
}
