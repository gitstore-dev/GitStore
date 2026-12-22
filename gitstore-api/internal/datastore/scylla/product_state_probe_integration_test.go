// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

//go:embed product_state_probe_integration_test.go product_mutation_recovery.go product_mutation_claims.go product_dependent_fences.go backend.go
var probeSources embed.FS

var probeToken = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
var probeContainerID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type probeOwnedReceipt struct {
	Schema           string                         `json:"schema"`
	Keyspace         string                         `json:"keyspace"`
	OwnershipLabel   string                         `json:"ownershipLabel"`
	Owner            string                         `json:"owner"`
	ContainerReceipt productPendingContainerReceipt `json:"containerReceipt"`
}
type probeItem struct {
	UID                          string `json:"uid"`
	OperationID                  string `json:"operationID"`
	IntentState                  string `json:"intentState"`
	ClaimState                   string `json:"claimState"`
	CanonicalAuthorityGeneration int64  `json:"canonicalAuthorityGeneration"`
	ClaimGeneration              int64  `json:"claimGeneration"`
	NamespaceUID                 string `json:"namespaceUID"`
	Residue                      bool   `json:"residue"`
}
type probeOutput struct {
	Schema                 string      `json:"schema"`
	Phase                  string      `json:"phase"`
	NamespaceUID           string      `json:"namespaceUID"`
	Keyspace               string      `json:"keyspace"`
	ScyllaBuild            string      `json:"scyllaBuild"`
	ProbeSourceHash        string      `json:"probeSourceHash"`
	StartedAtMillis        int64       `json:"startedAtMillis"`
	CompletedAtMillis      int64       `json:"completedAtMillis"`
	MonotonicElapsedMillis int64       `json:"monotonicElapsedMillis"`
	Count                  int         `json:"count"`
	Items                  []probeItem `json:"items"`
	Healthy                bool        `json:"healthy"`
	Source                 string      `json:"source"`
}

func probeCanonicalUUID(s string) bool {
	u, err := gocql.ParseUUID(s)
	return err == nil && u != (gocql.UUID{}) && u.String() == s
}

func probeValidate(receipt probeOwnedReceipt, pending productPendingIntentReceipt, keyspace, namespace string, count int) error {
	c := receipt.ContainerReceipt
	verified, err := time.Parse(time.RFC3339Nano, c.VerifiedAt)
	if receipt.Schema != "t027.owned-keyspace/v1" || !productPendingKeyspacePattern.MatchString(keyspace) || receipt.Keyspace != keyspace ||
		!probeToken.MatchString(receipt.Owner) || !probeToken.MatchString(receipt.OwnershipLabel) ||
		c.Owner != receipt.Owner || c.OwnershipLabel != receipt.OwnershipLabel || c.Role != "scylla" ||
		!probeContainerID.MatchString(c.ContainerID) || !probeToken.MatchString(strings.TrimPrefix(c.ContainerName, "/")) ||
		!strings.HasPrefix(strings.TrimPrefix(c.ContainerName, "/"), "gitstore-") || !strings.Contains(strings.ToLower(c.ContainerName), "scylla") ||
		err != nil || verified.After(time.Now().Add(time.Minute)) {
		return errors.New("unowned or malformed keyspace receipt")
	}
	if !probeCanonicalUUID(namespace) || pending.Schema != productPendingIntentReceiptSchema || pending.NamespaceUID != namespace ||
		pending.Keyspace != keyspace || pending.ContainerReceipt != c || pending.Count != count || count < 1 || count > productPendingIntentCount || len(pending.Intents) != count {
		return errors.New("pending receipt identity or count mismatch")
	}
	uids, operations := map[string]bool{}, map[string]bool{}
	for _, ref := range pending.Intents {
		if !probeCanonicalUUID(ref.UID) || !probeCanonicalUUID(ref.OperationID) || uids[ref.UID] || operations[ref.OperationID] {
			return errors.New("invalid or duplicate intent identity")
		}
		uids[ref.UID], operations[ref.OperationID] = true, true
	}
	return nil
}

func probeReadFile(path string, max int64) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("absolute file path required")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > max || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("input must be a bounded private regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(b)) > max {
		return nil, errors.New("input exceeds bound")
	}
	return b, nil
}

func probeVerifyContainer(ctx context.Context, r probeOwnedReceipt, addr string) error {
	data, err := exec.CommandContext(ctx, "docker", "inspect", r.ContainerReceipt.ContainerID).Output()
	if err != nil {
		return fmt.Errorf("inspect owned container: %w", err)
	}
	var current []struct {
		ID     string `json:"Id"`
		Name   string `json:"Name"`
		Image  string `json:"Image"`
		Config struct {
			Image  string            `json:"Image"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		State struct {
			Running bool `json:"Running"`
			Paused  bool `json:"Paused"`
		} `json:"State"`
		NetworkSettings struct {
			Ports map[string][]struct {
				HostIP   string `json:"HostIp"`
				HostPort string `json:"HostPort"`
			} `json:"Ports"`
		} `json:"NetworkSettings"`
	}
	if json.Unmarshal(data, &current) != nil || len(current) != 1 {
		return errors.New("malformed container inspection")
	}
	c := current[0]
	if c.ID != r.ContainerReceipt.ContainerID || strings.TrimPrefix(c.Name, "/") != strings.TrimPrefix(r.ContainerReceipt.ContainerName, "/") || c.Config.Labels[r.OwnershipLabel] != r.Owner || !c.State.Running || c.State.Paused || !strings.Contains(strings.ToLower(c.Config.Image+" "+c.Image), "scylla") {
		return errors.New("container ownership changed")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || (host != "localhost" && host != "127.0.0.1" && host != "::1") {
		return errors.New("probe endpoint must be a local owned container binding")
	}
	matched := false
	for _, binding := range c.NetworkSettings.Ports["9042/tcp"] {
		if binding.HostPort == port && (binding.HostIP == "" || binding.HostIP == "0.0.0.0" || binding.HostIP == "::" || binding.HostIP == host || (host == "localhost" && (binding.HostIP == "127.0.0.1" || binding.HostIP == "::1"))) {
			matched = true
		}
	}
	if !matched {
		return errors.New("probe endpoint is not bound to the owned Scylla container")
	}
	return nil
}

func probeHash() string {
	h := sha256.New()
	for _, name := range []string{"product_state_probe_integration_test.go", "product_mutation_recovery.go", "product_mutation_claims.go", "product_dependent_fences.go", "backend.go"} {
		b, err := probeSources.ReadFile(name)
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(b))
		_, _ = h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

type probeReader interface {
	read(context.Context, string, productPendingIntent) (probeItem, error)
}
type probeStore interface {
	readProductMutationIntentPage(context.Context, int8, string, int, ...bool) ([]productMutationIntent, error)
	readProductClaims(context.Context, *productRow) (productClaim, productClaim, error)
	readProductCanonicalRow(context.Context, string, gocql.UUID, time.Time, gocql.UUID) (*productRow, error)
}
type probeNative struct{ store probeStore }

func (n probeNative) read(ctx context.Context, namespace string, ref productPendingIntent) (probeItem, error) {
	ns, _ := gocql.ParseUUID(namespace)
	uid, _ := gocql.ParseUUID(ref.UID)
	item := probeItem{UID: ref.UID, OperationID: ref.OperationID, NamespaceUID: namespace, IntentState: "absent", ClaimState: "absent", Residue: true}
	rows, err := n.store.readProductMutationIntentPage(ctx, productNamespaceShard(ref.UID), ref.OperationID, 1, true)
	if err != nil {
		return item, err
	}
	if len(rows) > 1 {
		return item, errors.New("duplicate intent")
	}
	var row *productRow
	if len(rows) == 1 {
		in := rows[0]
		if in.NamespaceUID != ns || in.ProductUID != uid || in.OperationID != ref.OperationID || in.Operation != "create" || in.ProductShard != productNamespaceShard(ref.UID) {
			return item, errors.New("intent identity mismatch")
		}
		payload, e := decodeProductIntentPayload(in)
		if e != nil {
			return item, e
		}
		row = payload.Next
		if row == nil || row.NamespaceUID != ns || row.UID != uid || row.Name == "" || !row.CreationTimestamp.Equal(in.CreationTimestamp) {
			return item, errors.New("intent payload mismatch")
		}
		switch in.Phase {
		case "COMPLETE":
			item.IntentState = "completed"
		case "PREPARED":
			item.IntentState = "pending"
		default:
			return item, errors.New("unexpected intent phase")
		}
	} else {
		row = &productRow{NamespaceUID: ns, UID: uid}
	}
	// UID claim supplies the canonical key even after the intent has been deleted.
	name, claim, err := n.store.readProductClaims(ctx, row)
	if err != nil {
		return item, err
	}
	if !claim.Found {
		return item, nil
	}
	if claim.NamespaceUID != ns || claim.Generation < 1 || claim.Name == "" || claim.CreationTimestamp.IsZero() {
		return item, errors.New("UID claim identity mismatch")
	}
	if row.Name == "" {
		row.Name, row.CreationTimestamp = claim.Name, claim.CreationTimestamp
		name, claim, err = n.store.readProductClaims(ctx, row)
		if err != nil {
			return item, err
		}
	}
	if len(rows) == 1 && (claim.Generation != rows[0].UIDClaimGeneration || name.Generation != rows[0].NameClaimGeneration) {
		return item, errors.New("claim generation mismatch")
	}
	if !claim.Found || claim.NamespaceUID != ns || claim.Generation < 1 || claim.Name != row.Name || !claim.CreationTimestamp.Equal(row.CreationTimestamp) || !name.Found || name.NamespaceUID != ns || name.OwnerUID != uid || !name.CreationTimestamp.Equal(row.CreationTimestamp) || name.Generation < 1 {
		return item, errors.New("claim identity mismatch")
	}
	item.ClaimState, item.ClaimGeneration = strings.ToLower(claim.State), claim.Generation
	canonical, err := n.store.readProductCanonicalRow(ctx, row.Namespace, ns, row.CreationTimestamp, uid)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return item, err
	}
	if err == nil {
		if canonical.Name != row.Name || canonical.FenceGeneration < 1 {
			return item, errors.New("canonical identity or generation mismatch")
		}
		item.CanonicalAuthorityGeneration = canonical.FenceGeneration
	}
	if item.IntentState == "pending" {
		if claim.State == "CLAIMED" && name.State == "CLAIMED" && claim.OperationID == ref.OperationID && name.OperationID == ref.OperationID && canonical == nil {
			item.Residue = false
		}
		return item, nil
	}
	if claim.State == "LIVE" && name.State == "LIVE" && claim.OperationID == ref.OperationID && name.OperationID == ref.OperationID {
		item.ClaimState = "completed"
		if item.IntentState == "absent" && canonical != nil && canonical.MutationOperationID == "" {
			item.IntentState = "completed"
			item.Residue = false
		}
	}
	return item, nil
}

func probeCollect(ctx context.Context, refs []productPendingIntent, namespace string, reader probeReader) ([]probeItem, error) {
	if len(refs) == 0 || len(refs) > productPendingIntentCount || reader == nil {
		return nil, errors.New("invalid probe bounds")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int, 32)
	items := make([]probeItem, len(refs))
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				call, stop := context.WithTimeout(ctx, 5*time.Second)
				item, err := reader.read(call, namespace, refs[index])
				stop()
				if err != nil {
					once.Do(func() { first = err; cancel() })
					return
				}
				items[index] = item
			}
		}()
	}
	for i := range refs {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	if first != nil {
		return nil, first
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func TestProductStateProbe(t *testing.T) {
	if os.Getenv("GITSTORE_PRODUCT_STATE_PROBE_RUN") != "1" {
		t.Skip("owned state probe is an explicit opt-in")
	}
	env := func(s string) string { return os.Getenv("GITSTORE_PRODUCT_STATE_PROBE_" + s) }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	fail := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := probeReadFile(env("KEYSPACE_RECEIPT"), 16<<10)
	fail(err)
	var owned probeOwnedReceipt
	fail(json.Unmarshal(raw, &owned))
	raw, err = probeReadFile(env("INTENTS"), 512<<10)
	fail(err)
	var pending productPendingIntentReceipt
	fail(json.Unmarshal(raw, &pending))
	fail(probeValidate(owned, pending, env("KEYSPACE"), env("NAMESPACE_UID"), productPendingIntentCount))
	phase := env("PHASE")
	if phase != "start" && phase != "end" {
		t.Fatal("invalid phase")
	}
	output := env("OUTPUT")
	if !filepath.IsAbs(output) {
		t.Fatal("absolute output required")
	}
	dir, err := os.Stat(filepath.Dir(output))
	fail(err)
	if !dir.IsDir() || dir.Mode().Perm()&0077 != 0 {
		t.Fatal("output directory must be private")
	}
	if _, err = os.Lstat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("output already exists or is inaccessible")
	}
	addr := env("SCYLLA_ADDR")
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		t.Fatal("explicit host:port is required")
	}
	fail(probeVerifyContainer(ctx, owned, addr))
	hosts, portNum := parseHosts([]string{addr})
	if len(hosts) != 1 || portNum == 0 {
		t.Fatal("invalid Scylla address")
	}
	cluster := gocql.NewCluster(hosts...)
	cluster.Port = portNum
	cluster.Keyspace = owned.Keyspace
	cluster.Timeout = 5 * time.Second
	cluster.ConnectTimeout = 5 * time.Second
	cluster.IgnorePeerAddr = true
	cluster.DisableInitialHostLookup = true
	started := time.Now()
	rawSession, err := cluster.CreateSession()
	fail(err)
	defer rawSession.Close()
	store := &scyllaDatastore{session: gocqlx.NewSession(rawSession)}
	var build string
	call, stop := context.WithTimeout(ctx, 5*time.Second)
	err = rawSession.Query("SELECT release_version FROM system.local").WithContext(call).Scan(&build)
	stop()
	fail(err)
	if build == "" {
		t.Fatal("empty Scylla release version")
	}
	items, err := probeCollect(ctx, pending.Intents, pending.NamespaceUID, probeNative{store})
	fail(err)
	fail(probeVerifyContainer(ctx, owned, addr))
	completed := time.Now()
	result := probeOutput{Schema: "t027.live-state-probe/v1", Phase: phase, NamespaceUID: pending.NamespaceUID, Keyspace: owned.Keyspace, ScyllaBuild: build, ProbeSourceHash: probeHash(), StartedAtMillis: started.UnixMilli(), CompletedAtMillis: completed.UnixMilli(), MonotonicElapsedMillis: completed.Sub(started).Milliseconds(), Count: len(items), Items: items, Healthy: true, Source: "native-probe"}
	data, err := json.Marshal(result)
	fail(err)
	if len(data) > 512<<10 {
		t.Fatal("output exceeds bound")
	}
	file, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	fail(err)
	_, err = file.Write(append(data, '\n'))
	closeErr := file.Close()
	fail(errors.Join(err, closeErr))
}
