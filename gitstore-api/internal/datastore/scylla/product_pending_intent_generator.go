// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/gocql/gocql"
)

const (
	productPendingIntentReceiptSchema = "t027.pending-intents/v1"
	productPendingIntentFaultPoint    = "reserve-product-authority/before"
	productPendingIntentCount         = 1000
	productPendingIntentPageMax       = 256
	productPendingIntentWorkersMax    = 8
)

var productPendingKeyspacePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

type productPendingIntent struct {
	UID         string `json:"uid"`
	OperationID string `json:"operationID"`
}

type productPendingContainerReceipt struct {
	ContainerID    string `json:"containerID"`
	ContainerName  string `json:"containerName"`
	OwnershipLabel string `json:"ownershipLabel"`
	Owner          string `json:"owner"`
	Role           string `json:"role"`
	VerifiedAt     string `json:"verifiedAt"`
}

type productPendingIntentReceipt struct {
	Schema           string                         `json:"schema"`
	NamespaceUID     string                         `json:"namespaceUID"`
	Keyspace         string                         `json:"keyspace"`
	ContainerReceipt productPendingContainerReceipt `json:"containerReceipt"`
	FaultPoint       string                         `json:"faultPoint"`
	Count            int                            `json:"count"`
	Intents          []productPendingIntent         `json:"intents"`
	StartedAt        string                         `json:"startedAt"`
	CompletedAt      string                         `json:"completedAt"`
}

func generateProductPendingIntentReceipt(
	ctx context.Context,
	count, batchSize, concurrency int,
	namespaceUID, keyspace string,
	container productPendingContainerReceipt,
	produce func(context.Context, int, int) (productPendingIntent, error),
) (productPendingIntentReceipt, error) {
	if count < 1 || count > productPendingIntentCount || batchSize < 1 || batchSize > productPendingIntentPageMax ||
		concurrency < 1 || concurrency > productPendingIntentWorkersMax || produce == nil ||
		!productPendingKeyspacePattern.MatchString(keyspace) || container.Role != "scylla" ||
		container.ContainerID == "" || container.ContainerName == "" || container.OwnershipLabel == "" ||
		container.Owner == "" || container.VerifiedAt == "" {
		return productPendingIntentReceipt{}, fmt.Errorf("invalid Product pending-intent generator bounds or ownership receipt")
	}
	if _, err := gocql.ParseUUID(namespaceUID); err != nil {
		return productPendingIntentReceipt{}, fmt.Errorf("invalid Product Namespace UID")
	}
	if err := ctx.Err(); err != nil {
		return productPendingIntentReceipt{}, err
	}

	startedAt := time.Now().UTC()
	intents := make([]productPendingIntent, count)
	jobs := make(chan int, batchSize)
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var workers sync.WaitGroup
	var once sync.Once
	var firstErr error
	for worker := 0; worker < concurrency; worker++ {
		workers.Add(1)
		go func(worker int) {
			defer workers.Done()
			for index := range jobs {
				intent, err := produce(workCtx, worker, index)
				if err != nil {
					once.Do(func() { firstErr = err; cancel() })
					return
				}
				intents[index] = intent
			}
		}(worker)
	}

	enqueueErr := error(nil)
	for index := 0; index < count; index++ {
		select {
		case <-workCtx.Done():
			enqueueErr = workCtx.Err()
			index = count
		case jobs <- index:
		}
	}
	close(jobs)
	workers.Wait()
	if firstErr != nil {
		return productPendingIntentReceipt{}, firstErr
	}
	if enqueueErr != nil {
		return productPendingIntentReceipt{}, enqueueErr
	}
	if err := ctx.Err(); err != nil {
		return productPendingIntentReceipt{}, err
	}

	seenUIDs, seenOperations := make(map[string]struct{}, count), make(map[string]struct{}, count)
	for _, intent := range intents {
		uid, uidErr := gocql.ParseUUID(intent.UID)
		operation, operationErr := gocql.ParseUUID(intent.OperationID)
		if uidErr != nil || operationErr != nil || uid.String() != intent.UID || operation.String() != intent.OperationID {
			return productPendingIntentReceipt{}, fmt.Errorf("producer returned a non-canonical Product intent identity")
		}
		if _, exists := seenUIDs[intent.UID]; exists {
			return productPendingIntentReceipt{}, fmt.Errorf("producer returned a duplicate Product UID")
		}
		if _, exists := seenOperations[intent.OperationID]; exists {
			return productPendingIntentReceipt{}, fmt.Errorf("producer returned a duplicate Product operation ID")
		}
		seenUIDs[intent.UID], seenOperations[intent.OperationID] = struct{}{}, struct{}{}
	}
	sort.Slice(intents, func(i, j int) bool { return intents[i].UID < intents[j].UID })
	completedAt := time.Now().UTC()
	return productPendingIntentReceipt{
		Schema: productPendingIntentReceiptSchema, NamespaceUID: namespaceUID, Keyspace: keyspace,
		ContainerReceipt: container, FaultPoint: productPendingIntentFaultPoint, Count: count, Intents: intents,
		StartedAt: startedAt.Format(time.RFC3339Nano), CompletedAt: completedAt.Format(time.RFC3339Nano),
	}, nil
}
