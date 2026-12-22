// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const productGeneratorOwnedKeyspaceSchema = "t027.owned-keyspace/v1"

var (
	productGeneratorKeyspacePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)
	productGeneratorContainerID     = regexp.MustCompile(`^[a-f0-9]{64}$`)
	productGeneratorOwnerToken      = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	productGeneratorKeyspace        ownedProductPendingKeyspaceReceipt
	productGeneratorNamespace       string
	productGeneratorOutput          string
)

type ownedProductPendingKeyspaceReceipt struct {
	Schema           string                         `json:"schema"`
	Keyspace         string                         `json:"keyspace"`
	OwnershipLabel   string                         `json:"ownershipLabel"`
	Owner            string                         `json:"owner"`
	ContainerReceipt productPendingContainerReceipt `json:"containerReceipt"`
}

type productPendingContainerReceipt struct {
	ContainerID    string `json:"containerID"`
	ContainerName  string `json:"containerName"`
	OwnershipLabel string `json:"ownershipLabel"`
	Owner          string `json:"owner"`
	Role           string `json:"role"`
	VerifiedAt     string `json:"verifiedAt"`
}

type inspectedProductGeneratorContainer struct {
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
}

func configureOwnedProductPendingGenerator() error {
	for index, arg := range os.Args {
		if arg == "-test.run" && index+1 < len(os.Args) && os.Args[index+1] == "^TestProductPendingIntentGenerator$" {
			goto exactTestSelection
		}
		if arg == "-test.run=^TestProductPendingIntentGenerator$" {
			goto exactTestSelection
		}
	}
	return fmt.Errorf("owned generator mode only permits the exact TestProductPendingIntentGenerator test")

exactTestSelection:
	scyllaAddr = strings.TrimSpace(os.Getenv("GITSTORE_TEST_SCYLLA_ADDR"))
	if scyllaAddr == "" {
		return fmt.Errorf("GITSTORE_TEST_SCYLLA_ADDR is required; no default database endpoint is permitted")
	}
	receiptPath := os.Getenv("GITSTORE_PRODUCT_PENDING_INTENT_KEYSPACE_RECEIPT")
	if receiptPath == "" || !filepath.IsAbs(receiptPath) {
		return fmt.Errorf("an absolute owned keyspace receipt path is required")
	}
	info, err := os.Lstat(receiptPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() < 1 || info.Size() > 16*1024 {
		return fmt.Errorf("owned keyspace receipt must be a small regular file")
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("owned keyspace receipt must not be accessible to group or other users")
	}
	contents, err := os.ReadFile(receiptPath)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(contents, &productGeneratorKeyspace); err != nil {
		return fmt.Errorf("decode owned keyspace receipt: %w", err)
	}
	if productGeneratorKeyspace.Schema != productGeneratorOwnedKeyspaceSchema ||
		!productGeneratorKeyspacePattern.MatchString(productGeneratorKeyspace.Keyspace) ||
		productGeneratorKeyspace.Keyspace != os.Getenv("GITSTORE_PRODUCT_PENDING_INTENT_KEYSPACE") ||
		!productGeneratorOwnerToken.MatchString(productGeneratorKeyspace.Owner) ||
		!productGeneratorOwnerToken.MatchString(productGeneratorKeyspace.OwnershipLabel) {
		return fmt.Errorf("owned keyspace receipt does not match the explicit keyspace and owner declarations")
	}
	container := productGeneratorKeyspace.ContainerReceipt
	verifiedAt, verifiedErr := time.Parse(time.RFC3339Nano, container.VerifiedAt)
	if container.Role != "scylla" || container.Owner != productGeneratorKeyspace.Owner ||
		container.OwnershipLabel != productGeneratorKeyspace.OwnershipLabel ||
		!productGeneratorContainerID.MatchString(container.ContainerID) ||
		!productGeneratorOwnerToken.MatchString(strings.TrimPrefix(container.ContainerName, "/")) ||
		!strings.HasPrefix(strings.TrimPrefix(container.ContainerName, "/"), "gitstore-") ||
		!strings.Contains(strings.ToLower(container.ContainerName), "scylla") || verifiedErr != nil || verifiedAt.After(time.Now().Add(time.Minute)) {
		return fmt.Errorf("owned Scylla container receipt is malformed")
	}
	if err := verifyProductGeneratorContainer(container, productGeneratorKeyspace.Owner, productGeneratorKeyspace.OwnershipLabel); err != nil {
		return err
	}
	productGeneratorNamespace = os.Getenv("GITSTORE_PRODUCT_PENDING_INTENT_NAMESPACE_UID")
	namespaceUID, err := gocql.ParseUUID(productGeneratorNamespace)
	if err != nil || namespaceUID == (gocql.UUID{}) || namespaceUID.String() != productGeneratorNamespace {
		return fmt.Errorf("a canonical Namespace UID is required")
	}
	productGeneratorOutput = os.Getenv("GITSTORE_PRODUCT_PENDING_INTENT_OUTPUT")
	if !filepath.IsAbs(productGeneratorOutput) {
		return fmt.Errorf("an absolute receipt output path is required")
	}
	if _, err := os.Lstat(productGeneratorOutput); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("receipt output already exists or cannot be inspected")
	}
	parent, err := os.Stat(filepath.Dir(productGeneratorOutput))
	if err != nil || !parent.IsDir() || parent.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("receipt output directory must exist and be private")
	}
	scyllaKeyspace = productGeneratorKeyspace.Keyspace
	return nil
}

func verifyProductGeneratorContainer(receipt productPendingContainerReceipt, owner, ownershipLabel string) error {
	command := exec.Command("docker", "inspect", receipt.ContainerID)
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("cannot verify the owned Scylla container: %w", err)
	}
	var containers []inspectedProductGeneratorContainer
	if err := json.Unmarshal(output, &containers); err != nil || len(containers) != 1 {
		return fmt.Errorf("owned Scylla container inspection is malformed")
	}
	current := containers[0]
	if current.ID != receipt.ContainerID || strings.TrimPrefix(current.Name, "/") != strings.TrimPrefix(receipt.ContainerName, "/") ||
		current.Config.Labels[ownershipLabel] != owner || !current.State.Running || current.State.Paused ||
		!strings.Contains(strings.ToLower(current.Config.Image+" "+current.Image), "scylla") {
		return fmt.Errorf("owned Scylla container identity, owner, role, or running state changed")
	}
	return nil
}

func openOwnedProductPendingStore() (datastore.Datastore, error) {
	cfg := testScyllaConfigForKeyspace(scyllaKeyspace)
	cfg.AutoMigrate = false
	store, err := scylla.New(cfg, zap.NewNop(), 0)
	if err != nil {
		return nil, err
	}
	return store, nil
}

func TestProductPendingIntentGenerator(t *testing.T) {
	if os.Getenv("GITSTORE_PRODUCT_PENDING_INTENT_GENERATOR_RUN") != "1" {
		t.Skip("owned pending-intent generation is an explicit opt-in")
	}
	container := productGeneratorKeyspace.ContainerReceipt
	containerJSON, err := json.Marshal(container)
	require.NoError(t, err)
	generatorCtx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	seedStore, err := openOwnedProductPendingStore()
	require.NoError(t, err)
	namespace, err := seedStore.GetNamespace(generatorCtx, productGeneratorNamespace)
	require.NoError(t, err)
	require.Equal(t, productGeneratorNamespace, namespace.UID)
	require.NoError(t, seedStore.Close())

	stores := make([]datastore.Datastore, 4)
	for i := range stores {
		stores[i], err = openOwnedProductPendingStore()
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		for _, store := range stores {
			require.NoError(t, store.Close())
		}
	})
	runPrefix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	producer := func(ctx context.Context, worker, index int) (scylla.ProductMutationIntentSnapshotForTest, error) {
		store := stores[worker]
		product := &datastore.Product{
			UID: uuid.NewString(), Namespace: namespace.Name,
			Name:       fmt.Sprintf("pending-%s-%04d", runPrefix, index),
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
			CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			ResourceVersion:   "1", Generation: 1,
		}
		restore := scylla.FailMutationBeforeForTest(store, scylla.ProductPendingIntentFaultPointForTest)
		createErr := store.CreateProduct(ctx, product)
		restore()
		if createErr == nil {
			return scylla.ProductMutationIntentSnapshotForTest{}, fmt.Errorf("Product create unexpectedly passed the owned interruption hook")
		}
		pending, err := scylla.FindProductMutationIntentForUIDForTest(ctx, store, productGeneratorNamespace, product.UID)
		if err != nil {
			return scylla.ProductMutationIntentSnapshotForTest{}, fmt.Errorf("read acknowledged durable Product intent: %w", err)
		}
		if pending.NamespaceUID != productGeneratorNamespace || pending.ProductUID != product.UID ||
			pending.Operation != "create" || pending.Phase != "PREPARED" {
			return scylla.ProductMutationIntentSnapshotForTest{}, fmt.Errorf("intent did not remain durably pending after the selected fault point")
		}
		_, readErr := store.GetProduct(ctx, product.UID)
		if !errors.Is(readErr, datastore.ErrProjectionNotReady) {
			return scylla.ProductMutationIntentSnapshotForTest{}, fmt.Errorf("pending Product claim was not fenced from ordinary reads")
		}
		return pending, nil
	}

	receipt, err := scylla.GenerateProductPendingIntentReceiptForTest(
		generatorCtx, scylla.ProductPendingIntentCountForTest, 32, 4, productGeneratorNamespace,
		scyllaKeyspace, containerJSON, producer,
	)
	require.NoError(t, err)
	var receiptSummary struct {
		Count   int `json:"count"`
		Intents []struct {
			UID         string `json:"uid"`
			OperationID string `json:"operationID"`
		} `json:"intents"`
	}
	require.NoError(t, json.Unmarshal(receipt, &receiptSummary))
	require.Equal(t, scylla.ProductPendingIntentCountForTest, receiptSummary.Count)
	require.Len(t, receiptSummary.Intents, scylla.ProductPendingIntentCountForTest)
	for _, intent := range receiptSummary.Intents {
		pending, err := scylla.FindProductMutationIntentForUIDForTest(
			generatorCtx, stores[0], productGeneratorNamespace, intent.UID,
		)
		require.NoError(t, err)
		require.Equal(t, intent.OperationID, pending.OperationID)
		require.Equal(t, productGeneratorNamespace, pending.NamespaceUID)
		require.Equal(t, intent.UID, pending.ProductUID)
		require.Equal(t, "create", pending.Operation)
		require.Equal(t, "PREPARED", pending.Phase)
		_, readErr := stores[0].GetProduct(generatorCtx, intent.UID)
		require.ErrorIs(t, readErr, datastore.ErrProjectionNotReady)
	}
	var receiptDocument map[string]any
	require.NoError(t, json.Unmarshal(receipt, &receiptDocument))
	require.NoError(t, verifyProductGeneratorContainer(
		container, productGeneratorKeyspace.Owner, productGeneratorKeyspace.OwnershipLabel,
	))
	receiptDocument["completedAt"] = time.Now().UTC().Format(time.RFC3339Nano)
	receipt, err = json.Marshal(receiptDocument)
	require.NoError(t, err)
	output, err := os.OpenFile(productGeneratorOutput, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, writeErr := output.Write(append(receipt, '\n'))
	closeErr := output.Close()
	require.NoError(t, errors.Join(writeErr, closeErr))
	info, err := os.Stat(productGeneratorOutput)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	t.Logf("durable pending-intent receipt written to %s", productGeneratorOutput)
}
