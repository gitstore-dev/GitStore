// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	productRecoveryPending     = 1000
	productRecoveryWindow      = 5 * time.Minute
	productRecoveryMaxPageRows = 250
	productRecoveryMaxQueries  = 2000
	productRecoveryMaxPages    = 2000
	productRecoveryMaxRetries  = 100
	productRecoverySchema      = "t027.recovery-evidence/v1"
	productPendingSchema       = "t027.pending-intents/v1"
)

var (
	productRecoverySHA1   = regexp.MustCompile(`^[a-f0-9]{40}$`)
	productRecoverySHA256 = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// productPendingIntentReceipt is emitted by the owned pending-intent fixture.
// Keep containerReceipt opaque here: it is hashed and bound to the explicit
// ownership proof without copying container-specific details into other logs.
type productPendingIntentReceipt struct {
	Schema           string                 `json:"schema"`
	NamespaceUID     string                 `json:"namespaceUID"`
	Keyspace         string                 `json:"keyspace"`
	ContainerReceipt json.RawMessage        `json:"containerReceipt"`
	FaultPoint       string                 `json:"faultPoint"`
	Count            int                    `json:"count"`
	Intents          []productPendingIntent `json:"intents"`
	StartedAt        time.Time              `json:"startedAt"`
	CompletedAt      time.Time              `json:"completedAt"`
}

type productPendingIntent struct {
	UID         string `json:"uid"`
	OperationID string `json:"operationID"`
}

type productRecoveryExpectations struct {
	SourceRevision string
	ConfigSHA256   string
	ScyllaBuildID  string
}

type productRecoveryOwnership struct {
	Owner                  string   `json:"owner"`
	OwnershipLabel         string   `json:"ownershipLabel"`
	Keyspace               string   `json:"keyspace"`
	ContainerID            string   `json:"containerID"`
	ContainerReceiptSHA256 string   `json:"containerReceiptSHA256"`
	Verified               bool     `json:"verified"`
	APIContainerIDs        []string `json:"apiContainerIDs"`
}

type productRecoveryContainerReceipt struct {
	ContainerID    string `json:"containerID"`
	ContainerName  string `json:"containerName,omitempty"`
	VerifiedAt     string `json:"verifiedAt,omitempty"`
	Owner          string `json:"owner"`
	OwnershipLabel string `json:"ownershipLabel"`
	Role           string `json:"role"`
}

type productRecoveryAPIProcess struct {
	Endpoint                         string    `json:"endpoint,omitempty"`
	ContainerID                      string    `json:"containerID"`
	ProcessInstanceID                string    `json:"processInstanceID"`
	GraphQLResponseProcessInstanceID string    `json:"graphqlResponseProcessInstanceID"`
	MetricsProcessInstanceID         string    `json:"metricsProcessInstanceID"`
	ContainerProcessInstanceID       string    `json:"containerProcessInstanceID"`
	ImageID                          string    `json:"imageID,omitempty"`
	ConfigHash                       string    `json:"configHash,omitempty"`
	CapturedAtMillis                 int64     `json:"capturedAtMillis,omitempty"`
	Source                           string    `json:"source,omitempty"`
	ContainerStartedAt               time.Time `json:"containerStartedAt,omitempty"`
	BuildID                          string    `json:"buildID"`
	ConfigSHA256                     string    `json:"configSHA256"`
	Owner                            string    `json:"owner"`
	Live                             bool      `json:"live"`
	StartedAt                        time.Time `json:"startedAt"`
	RestartCount                     int       `json:"restartCount"`
	ObservedAt                       time.Time `json:"observedAt"`
}

type productRecoveryScyllaEvidence struct {
	BuildID   string `json:"buildID"`
	Version   string `json:"version"`
	NodeCount int    `json:"nodeCount"`
}

type productRecoveryProof struct {
	ObservedAt          time.Time `json:"observedAt"`
	NamespaceUID        string    `json:"namespaceUID"`
	FaultPoint          string    `json:"faultPoint"`
	PendingCount        int       `json:"pendingCount"`
	RecoveredCount      int       `json:"recoveredCount"`
	PendingUIDsSHA256   string    `json:"pendingUIDsSHA256"`
	RecoveredUIDsSHA256 string    `json:"recoveredUIDsSHA256"`
	ReceiptSHA256       string    `json:"receiptSHA256"`
}

type productRecoveryFaultEvidence struct {
	FaultPoint             string               `json:"faultPoint"`
	Declared               bool                 `json:"declared"`
	InjectedAt             time.Time            `json:"injectedAt"`
	OwnedKeyspace          string               `json:"ownedKeyspace"`
	ContainerReceiptSHA256 string               `json:"containerReceiptSHA256"`
	ReceiptSHA256          string               `json:"receiptSHA256"`
	PreProof               productRecoveryProof `json:"preProof"`
	PostProof              productRecoveryProof `json:"postProof"`
}

type productRecoveryActivation struct {
	Keyspace             string    `json:"keyspace"`
	NamespaceUID         string    `json:"namespaceUID"`
	ObservedAt           time.Time `json:"observedAt"`
	Ready                bool      `json:"ready"`
	SchemaReady          bool      `json:"schemaReady"`
	NamespaceFencesReady bool      `json:"namespaceFencesReady"`
	RecoveryWorkerReady  bool      `json:"recoveryWorkerReady"`
}

type productRecoveryDatabaseObservation struct {
	ObservedAt time.Time `json:"observedAt"`
	Healthy    bool      `json:"healthy"`
	NodesUp    int       `json:"nodesUp"`
}

type productRecoveryIntentObservation struct {
	UID                   string `json:"uid"`
	OperationID           string `json:"operationID"`
	NamespaceUID          string `json:"namespaceUID"`
	AuthorityCanonical    bool   `json:"authorityCanonical"`
	AuthorityUID          string `json:"authorityUID"`
	AuthorityOperationID  string `json:"authorityOperationID"`
	AuthorityNamespaceUID string `json:"authorityNamespaceUID"`
	AuthorityState        string `json:"authorityState"`
	AuthorityGeneration   int64  `json:"authorityGeneration"`
	ClaimUID              string `json:"claimUID"`
	ClaimOperationID      string `json:"claimOperationID"`
	ClaimGeneration       int64  `json:"claimGeneration"`
	ClaimNamespaceUID     string `json:"claimNamespaceUID"`
	ClaimState            string `json:"claimState"`
	Residue               bool   `json:"residue"`
}

type productRecoveryOutcome struct {
	CompletedAt      time.Time                          `json:"completedAt"`
	RecoveredCount   int                                `json:"recoveredCount"`
	PendingRemaining int                                `json:"pendingRemaining"`
	IntentResidue    int                                `json:"intentResidue"`
	ClaimResidue     int                                `json:"claimResidue"`
	Queries          int                                `json:"queries"`
	Pages            int                                `json:"pages"`
	MaxPageRows      int                                `json:"maxPageRows"`
	Retries          int                                `json:"retries"`
	Intents          []productRecoveryIntentObservation `json:"intents"`
}

type productRecoveryRestoration struct {
	ReceiptSHA256     string    `json:"receiptSHA256"`
	ObservedAt        time.Time `json:"observedAt"`
	Status            string    `json:"status"`
	OwnedKeyspace     string    `json:"ownedKeyspace"`
	ContainerID       string    `json:"containerID"`
	ContainerRunning  bool      `json:"containerRunning"`
	KeyspacePreserved bool      `json:"keyspacePreserved"`
	PendingCount      int       `json:"pendingCount"`
	ResidueCount      int       `json:"residueCount"`
}

type productRecoveryEvidence struct {
	Source                   string                               `json:"source,omitempty"`
	DeployedProof            bool                                 `json:"deployedProof"`
	NonDeployed              bool                                 `json:"nonDeployed"`
	Schema                   string                               `json:"schema"`
	RunID                    string                               `json:"runID"`
	SourceRevision           string                               `json:"sourceRevision"`
	BuiltRevision            string                               `json:"builtRevision"`
	WorktreeDirty            bool                                 `json:"worktreeDirty"`
	RunStartedAt             time.Time                            `json:"runStartedAt"`
	ConfigSHA256             string                               `json:"configSHA256"`
	NamespaceUID             string                               `json:"namespaceUID"`
	Keyspace                 string                               `json:"keyspace"`
	PendingReceipt           productPendingIntentReceipt          `json:"pendingReceipt,omitempty"`
	PendingAtStartObservedAt time.Time                            `json:"pendingAtStartObservedAt"`
	RecoveryStartAt          time.Time                            `json:"recoveryStartAt"`
	Ownership                productRecoveryOwnership             `json:"ownership"`
	APIProcesses             []productRecoveryAPIProcess          `json:"apiProcesses"`
	Scylla                   productRecoveryScyllaEvidence        `json:"scylla"`
	Fault                    productRecoveryFaultEvidence         `json:"fault"`
	Activation               productRecoveryActivation            `json:"activation"`
	DatabaseHealth           []productRecoveryDatabaseObservation `json:"databaseHealth"`
	Recovery                 productRecoveryOutcome               `json:"recovery"`
	StateCapture             *t027RecoveryStateObservation        `json:"stateCapture,omitempty"`
	trustedStateCapture      bool                                 `json:"-"`
	TerminalRestoration      productRecoveryRestoration           `json:"terminalRestoration"`
}

// collectProductRecoveryEvidence validates caller-supplied offline observations.
// It cannot establish deployment provenance or produce deployed evidence.
func collectProductRecoveryEvidence(pendingJSON, observationsJSON []byte, expected productRecoveryExpectations) ([]byte, error) {
	var pending productPendingIntentReceipt
	if err := decodeStrictJSON(pendingJSON, &pending); err != nil {
		return nil, fmt.Errorf("decode pending-intent receipt: %w", err)
	}
	var evidence productRecoveryEvidence
	if err := decodeStrictJSON(observationsJSON, &evidence); err != nil {
		return nil, fmt.Errorf("decode recovery observations: %w", err)
	}
	if evidence.Source != "" || evidence.DeployedProof || evidence.NonDeployed {
		return nil, errors.New("caller-supplied observations cannot declare evidence provenance")
	}
	evidence.PendingReceipt = pending
	if err := validateProductRecoveryEvidence(evidence, expected); err != nil {
		return nil, err
	}
	evidence.Source = "offline-validation"
	evidence.NonDeployed = true
	return json.MarshalIndent(evidence, "", "  ")
}

func decodeStrictJSON(data []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values are not allowed")
		}
		return err
	}
	return nil
}

func jsonDigest(raw json.RawMessage) string {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return ""
	}
	digest := sha256.Sum256(compact.Bytes())
	return hex.EncodeToString(digest[:])
}

func stringSetDigest(values []string) string {
	ordered := slices.Clone(values)
	sort.Strings(ordered)
	digest := sha256.Sum256([]byte(strings.Join(ordered, "\n")))
	return hex.EncodeToString(digest[:])
}

func validateProductRecoveryEvidence(e productRecoveryEvidence, expected productRecoveryExpectations) error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if e.Schema != productRecoverySchema || e.RunID == "" {
		fail("schema must be %q and runID is required", productRecoverySchema)
	}
	if !productRecoverySHA1.MatchString(e.SourceRevision) || e.SourceRevision != expected.SourceRevision ||
		e.BuiltRevision != e.SourceRevision || e.WorktreeDirty {
		fail("source build must match the expected clean revision")
	}
	if !productRecoverySHA256.MatchString(e.ConfigSHA256) || e.ConfigSHA256 != expected.ConfigSHA256 {
		fail("configuration digest does not match the declared deployment")
	}
	if e.NamespaceUID == "" || e.Keyspace == "" {
		fail("namespace UID and owned keyspace are required")
	}

	p := e.PendingReceipt
	if e.StateCapture != nil {
		if err := validateT027StateObservation(*e.StateCapture, p); err != nil {
			fail("state capture is invalid: %v", err)
		}
	}
	if e.DeployedProof && (e.Source != "live-capture" || e.NonDeployed || e.StateCapture == nil ||
		!e.trustedStateCapture || e.StateCapture.Source != t027LiveStateSourceLive) {
		fail("deployed proof requires trusted native state probes and live API capture")
	}
	for _, api := range e.APIProcesses {
		if api.Source == "live-capture" && e.Source != "offline-validation" &&
			(e.StateCapture == nil || !e.trustedStateCapture || e.StateCapture.Source != t027LiveStateSourceLive) {
			fail("live API identity capture cannot certify recovery without a real datastore state reader")
			break
		}
	}
	if p.Schema != productPendingSchema || p.NamespaceUID == "" || p.NamespaceUID != e.NamespaceUID ||
		p.Keyspace == "" || p.Keyspace != e.Keyspace || p.FaultPoint == "" || p.Count != productRecoveryPending ||
		len(p.Intents) != productRecoveryPending {
		fail("pending-intent receipt must bind this Namespace/keyspace and contain exactly %d intents", productRecoveryPending)
	}
	if len(bytes.TrimSpace(p.ContainerReceipt)) == 0 || !json.Valid(p.ContainerReceipt) ||
		bytes.Equal(bytes.TrimSpace(p.ContainerReceipt), []byte("null")) {
		fail("pending-intent receipt requires a valid container receipt")
	}
	if e.RunStartedAt.IsZero() || p.StartedAt.IsZero() || p.StartedAt.Before(e.RunStartedAt) ||
		p.CompletedAt.Before(p.StartedAt) || p.CompletedAt.IsZero() {
		fail("pending-intent receipt must be fresh within this evidence run")
	}
	pendingUIDs := make([]string, 0, len(p.Intents))
	pendingByUID := make(map[string]string, len(p.Intents))
	pendingOps := make(map[string]struct{}, len(p.Intents))
	for _, intent := range p.Intents {
		if intent.UID == "" || intent.OperationID == "" {
			fail("pending intent UID and operationID must be present")
			continue
		}
		if _, ok := pendingByUID[intent.UID]; ok {
			fail("pending intent UIDs must be unique")
		}
		if _, ok := pendingOps[intent.OperationID]; ok {
			fail("pending intent operationIDs must be unique")
		}
		pendingByUID[intent.UID] = intent.OperationID
		pendingOps[intent.OperationID] = struct{}{}
		pendingUIDs = append(pendingUIDs, intent.UID)
	}
	pendingUIDDigest := stringSetDigest(pendingUIDs)
	if e.PendingAtStartObservedAt.IsZero() || e.PendingAtStartObservedAt.Before(p.CompletedAt) ||
		e.PendingAtStartObservedAt.After(e.RecoveryStartAt) || e.RecoveryStartAt.IsZero() {
		fail("pending-at-start observation must follow the generator receipt and precede recovery start")
	}

	owner := e.Ownership
	containerDigest := jsonDigest(p.ContainerReceipt)
	var containerProof productRecoveryContainerReceipt
	containerErr := decodeStrictJSON(p.ContainerReceipt, &containerProof)
	if containerErr != nil || !owner.Verified || owner.Owner == "" || owner.OwnershipLabel == "" ||
		owner.Keyspace != e.Keyspace || owner.ContainerID == "" ||
		!productRecoverySHA256.MatchString(owner.ContainerReceiptSHA256) || owner.ContainerReceiptSHA256 != containerDigest ||
		containerProof.ContainerID != owner.ContainerID || containerProof.Owner != owner.Owner ||
		containerProof.OwnershipLabel != owner.OwnershipLabel || containerProof.Role != "scylla" {
		fail("an explicitly owned keyspace and matching Scylla container receipt are required")
	}

	if len(e.APIProcesses) != 2 {
		fail("exactly two live API process receipts are required")
	} else {
		processIDs := make(map[string]struct{}, 2)
		apiContainers := make(map[string]struct{}, 2)
		liveContainers := 0
		var commonImageConfig string
		containerIDs := make([]string, 0, 2)
		var commonBuild, commonConfig string
		for i, api := range e.APIProcesses {
			if api.ProcessInstanceID == "" || api.GraphQLResponseProcessInstanceID != api.ProcessInstanceID ||
				api.MetricsProcessInstanceID != api.ProcessInstanceID || api.ContainerProcessInstanceID != api.ProcessInstanceID {
				fail("API process %d response, metrics and container identities must match", i)
			}
			if _, ok := processIDs[api.ProcessInstanceID]; ok {
				fail("API process identities must be distinct")
			}
			processIDs[api.ProcessInstanceID] = struct{}{}
			if api.ContainerID == "" || api.Owner != owner.Owner || !api.Live || api.StartedAt.IsZero() ||
				api.StartedAt.After(e.RecoveryStartAt.Add(productRecoveryWindow)) || (e.StateCapture == nil && api.StartedAt.After(e.RecoveryStartAt)) || api.StartedAt.After(api.ObservedAt) || api.RestartCount != 0 ||
				api.ObservedAt.Before(e.RecoveryStartAt) || (api.Endpoint == "" && api.ObservedAt.After(e.Recovery.CompletedAt)) {
				fail("API process %d must be live, owned, unrestarted and observed during recovery", i)
			}
			if _, exists := apiContainers[api.ContainerID]; exists {
				fail("API process receipts must belong to distinct owned containers")
			}
			apiContainers[api.ContainerID] = struct{}{}
			containerIDs = append(containerIDs, api.ContainerID)
			if !productRecoverySHA1.MatchString(api.BuildID) || api.BuildID != e.SourceRevision || api.ConfigSHA256 != e.ConfigSHA256 {
				fail("API process %d build and configuration must match the declared deployment", i)
			}
			if api.Endpoint != "" {
				liveContainers++
				if api.ContainerStartedAt.IsZero() || !api.ContainerStartedAt.Equal(api.StartedAt) ||
					api.ImageID == "" || !productRecoverySHA256.MatchString(strings.TrimPrefix(api.ImageID, "sha256:")) ||
					!productRecoverySHA256.MatchString(api.ConfigHash) || api.CapturedAtMillis <= 0 || api.Source != "live-capture" {
					fail("API process %d lacks complete live-capture provenance", i)
				}
				if i == 0 {
					commonImageConfig = api.ConfigHash
				} else if api.ConfigHash != commonImageConfig {
					fail("both API processes must use the same inspected configuration")
				}
			} else if api.ImageID != "" || api.ConfigHash != "" || api.CapturedAtMillis != 0 {
				fail("API process %d mixes offline and live-capture fields", i)
			}
			if i == 0 {
				commonBuild, commonConfig = api.BuildID, api.ConfigSHA256
			} else if api.BuildID != commonBuild || api.ConfigSHA256 != commonConfig {
				fail("both API processes must use the same build and configuration")
			}
		}
		if liveContainers != 0 && liveContainers != 2 {
			fail("live-capture requires both API process receipts")
		}
		if len(owner.APIContainerIDs) != 2 || !sameStrings(owner.APIContainerIDs, containerIDs) {
			fail("both live API containers must match the owned deployment receipt")
		}
	}
	if expected.ScyllaBuildID == "" || e.Scylla.BuildID == "" || e.Scylla.BuildID != expected.ScyllaBuildID ||
		e.Scylla.Version == "" || e.Scylla.NodeCount < 1 {
		fail("the exact declared Scylla build and live node count are required")
	}

	fault := e.Fault
	if !fault.Declared || fault.FaultPoint == "" || fault.FaultPoint != p.FaultPoint ||
		fault.OwnedKeyspace != e.Keyspace || fault.ContainerReceiptSHA256 != owner.ContainerReceiptSHA256 ||
		!productRecoverySHA256.MatchString(fault.ReceiptSHA256) || fault.InjectedAt.IsZero() ||
		(e.StateCapture != nil && fault.InjectedAt.After(e.RecoveryStartAt)) || fault.InjectedAt.After(e.Recovery.CompletedAt) {
		fail("fault must match the pending receipt and carry declared owned pre/post evidence")
	}
	if fault.PreProof.NamespaceUID != e.NamespaceUID || fault.PreProof.FaultPoint != p.FaultPoint ||
		fault.PreProof.PendingCount != productRecoveryPending || fault.PreProof.PendingUIDsSHA256 != pendingUIDDigest ||
		!productRecoverySHA256.MatchString(fault.PreProof.ReceiptSHA256) ||
		fault.PreProof.ObservedAt.Before(e.PendingAtStartObservedAt) || fault.PreProof.ObservedAt.After(fault.InjectedAt) {
		fail("fault pre-proof must establish the exact pending ID set before injection")
	}
	if fault.PostProof.NamespaceUID != e.NamespaceUID || fault.PostProof.FaultPoint != p.FaultPoint ||
		fault.PostProof.RecoveredCount != productRecoveryPending || fault.PostProof.PendingCount != 0 ||
		fault.PostProof.RecoveredUIDsSHA256 != pendingUIDDigest || !productRecoverySHA256.MatchString(fault.PostProof.ReceiptSHA256) ||
		fault.PostProof.ObservedAt.Before(e.Recovery.CompletedAt) {
		fail("fault post-proof must establish full recovery and zero pending intents")
	}

	a := e.Activation
	if !a.Ready || !a.SchemaReady || !a.NamespaceFencesReady || !a.RecoveryWorkerReady || a.Keyspace != e.Keyspace ||
		a.NamespaceUID != e.NamespaceUID || a.ObservedAt.IsZero() || a.ObservedAt.After(e.RecoveryStartAt) {
		fail("activation readiness must cover this Namespace and keyspace before recovery starts")
	}

	r := e.Recovery
	if r.CompletedAt.IsZero() || r.CompletedAt.Before(e.RecoveryStartAt) || r.CompletedAt.Sub(e.RecoveryStartAt) > productRecoveryWindow {
		fail("recovery must complete within %s of its declared start", productRecoveryWindow)
	}
	if r.RecoveredCount != productRecoveryPending || r.PendingRemaining != 0 || r.IntentResidue != 0 || r.ClaimResidue != 0 ||
		r.Queries <= 0 || r.Queries > productRecoveryMaxQueries || r.Pages <= 0 || r.Pages > productRecoveryMaxPages ||
		r.MaxPageRows <= 0 || r.MaxPageRows > productRecoveryMaxPageRows || r.Retries < 0 || r.Retries > productRecoveryMaxRetries {
		fail("recovery counts, residue or bounded query/page/retry limits are invalid")
	}
	if len(r.Intents) != productRecoveryPending {
		fail("recovery must include exactly %d per-intent canonical authority and claim proofs", productRecoveryPending)
	}
	seenRecovered := make(map[string]struct{}, len(r.Intents))
	for _, observed := range r.Intents {
		expectedOperation, exists := pendingByUID[observed.UID]
		if !exists || observed.OperationID != expectedOperation {
			fail("recovery intent UID/operationID does not match the pending receipt")
			continue
		}
		if _, duplicate := seenRecovered[observed.UID]; duplicate {
			fail("recovery intent UIDs must be unique")
		}
		seenRecovered[observed.UID] = struct{}{}
		if observed.NamespaceUID != e.NamespaceUID || !observed.AuthorityCanonical || observed.AuthorityUID != observed.UID ||
			observed.AuthorityOperationID != expectedOperation || observed.AuthorityNamespaceUID != e.NamespaceUID ||
			observed.AuthorityState == "" || strings.EqualFold(observed.AuthorityState, "stale_namespace") ||
			observed.AuthorityGeneration <= 0 {
			fail("intent %s lacks canonical authority for the current Namespace incarnation", observed.UID)
		}
		if observed.ClaimUID != observed.UID || observed.ClaimOperationID != expectedOperation ||
			observed.ClaimNamespaceUID != e.NamespaceUID || observed.ClaimState != "completed" ||
			observed.ClaimGeneration <= 0 || observed.AuthorityGeneration <= 0 {
			fail("intent %s lacks its matching completed identity claim", observed.UID)
		}
		if observed.Residue {
			fail("intent %s has unresolved intent or claim residue", observed.UID)
		}
	}
	if len(seenRecovered) != productRecoveryPending {
		fail("recovery omitted one or more pending intent UIDs")
	}

	if len(e.DatabaseHealth) < 2 {
		fail("database health needs monotonic observations spanning recovery")
	} else {
		previous := time.Time{}
		coversStart, coversEnd := false, false
		for _, sample := range e.DatabaseHealth {
			if sample.ObservedAt.IsZero() || (!previous.IsZero() && !sample.ObservedAt.After(previous)) {
				fail("database health observation times must be strictly monotonic")
			}
			if !sample.Healthy || sample.NodesUp != e.Scylla.NodeCount {
				fail("database must remain healthy with every Scylla node up")
			}
			if !sample.ObservedAt.After(e.RecoveryStartAt) || sample.ObservedAt.Equal(e.RecoveryStartAt) {
				coversStart = true
			}
			if !sample.ObservedAt.Before(r.CompletedAt) {
				coversEnd = true
			}
			previous = sample.ObservedAt
		}
		if !coversStart || !coversEnd {
			fail("database health observations must cover recovery start and completion")
		}
	}

	t := e.TerminalRestoration
	if !productRecoverySHA256.MatchString(t.ReceiptSHA256) || t.ObservedAt.Before(r.CompletedAt) || t.Status != "restored" ||
		t.OwnedKeyspace != e.Keyspace || t.ContainerID != owner.ContainerID || !t.ContainerRunning || !t.KeyspacePreserved ||
		t.PendingCount != 0 || t.ResidueCount != 0 {
		fail("terminal restoration receipt must prove the owned container/keyspace is safely restored")
	}
	return errors.Join(errs...)
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	a, b := slices.Clone(left), slices.Clone(right)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

func productRecoveryFixture() (productPendingIntentReceipt, productRecoveryEvidence, productRecoveryExpectations) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	revision := strings.Repeat("a", 40)
	configDigest := strings.Repeat("d", 64)
	scyllaBuild := "scylla-3.0.8-build-20261201"
	containerReceipt := json.RawMessage(`{"containerID":"scylla-owned-1","owner":"owned-fixture","ownershipLabel":"com.docker.compose.project","role":"scylla"}`)
	pending := productPendingIntentReceipt{
		Schema: productPendingSchema, NamespaceUID: "namespace-uid", Keyspace: "gitstore_t027_owned",
		ContainerReceipt: containerReceipt, FaultPoint: "after-claim-reservation", Count: productRecoveryPending,
		StartedAt: base, CompletedAt: base.Add(5 * time.Second),
	}
	for i := 0; i < productRecoveryPending; i++ {
		pending.Intents = append(pending.Intents, productPendingIntent{
			UID: fmt.Sprintf("product-%04d", i), OperationID: fmt.Sprintf("operation-%04d", i),
		})
	}
	receiptDigest := jsonDigest(containerReceipt)
	start := base.Add(10 * time.Second)
	done := start.Add(90 * time.Second)
	uidList := make([]string, 0, len(pending.Intents))
	for _, intent := range pending.Intents {
		uidList = append(uidList, intent.UID)
	}
	uidDigest := stringSetDigest(uidList)
	evidence := productRecoveryEvidence{
		Schema: productRecoverySchema, RunID: "t027-local-run", SourceRevision: revision, BuiltRevision: revision,
		RunStartedAt: base.Add(-time.Second), ConfigSHA256: configDigest,
		NamespaceUID: pending.NamespaceUID, Keyspace: pending.Keyspace,
		PendingAtStartObservedAt: base.Add(6 * time.Second), RecoveryStartAt: start,
		Ownership: productRecoveryOwnership{
			Owner: "owned-fixture", OwnershipLabel: "com.docker.compose.project", Keyspace: pending.Keyspace,
			ContainerID:            "scylla-owned-1",
			ContainerReceiptSHA256: receiptDigest, Verified: true, APIContainerIDs: []string{"api-owned-a", "api-owned-b"},
		},
		Scylla: productRecoveryScyllaEvidence{BuildID: scyllaBuild, Version: "3.0.8", NodeCount: 3},
		Fault: productRecoveryFaultEvidence{
			FaultPoint: pending.FaultPoint, Declared: true, InjectedAt: start.Add(20 * time.Second),
			OwnedKeyspace: pending.Keyspace, ContainerReceiptSHA256: receiptDigest, ReceiptSHA256: strings.Repeat("c", 64),
			PreProof: productRecoveryProof{
				ObservedAt: start.Add(10 * time.Second), NamespaceUID: pending.NamespaceUID, FaultPoint: pending.FaultPoint,
				PendingCount: productRecoveryPending, PendingUIDsSHA256: uidDigest, ReceiptSHA256: strings.Repeat("e", 64),
			},
			PostProof: productRecoveryProof{
				ObservedAt: done.Add(time.Second), NamespaceUID: pending.NamespaceUID, FaultPoint: pending.FaultPoint,
				RecoveredCount: productRecoveryPending, PendingUIDsSHA256: uidDigest, RecoveredUIDsSHA256: uidDigest,
				ReceiptSHA256: strings.Repeat("f", 64),
			},
		},
		Activation: productRecoveryActivation{
			Keyspace: pending.Keyspace, NamespaceUID: pending.NamespaceUID, ObservedAt: base.Add(8 * time.Second),
			Ready: true, SchemaReady: true, NamespaceFencesReady: true, RecoveryWorkerReady: true,
		},
		DatabaseHealth: []productRecoveryDatabaseObservation{
			{ObservedAt: start, Healthy: true, NodesUp: 3},
			{ObservedAt: done, Healthy: true, NodesUp: 3},
		},
		Recovery: productRecoveryOutcome{
			CompletedAt: done, RecoveredCount: productRecoveryPending, Queries: 40, Pages: 40, MaxPageRows: 250, Retries: 2,
		},
		TerminalRestoration: productRecoveryRestoration{
			ReceiptSHA256: strings.Repeat("b", 64), ObservedAt: done.Add(2 * time.Second), Status: "restored",
			OwnedKeyspace: pending.Keyspace, ContainerID: "scylla-owned-1", ContainerRunning: true,
			KeyspacePreserved: true,
		},
	}
	for i, intent := range pending.Intents {
		evidence.Recovery.Intents = append(evidence.Recovery.Intents, productRecoveryIntentObservation{
			UID: intent.UID, OperationID: intent.OperationID, NamespaceUID: pending.NamespaceUID,
			AuthorityCanonical: true, AuthorityUID: intent.UID, AuthorityOperationID: intent.OperationID,
			AuthorityNamespaceUID: pending.NamespaceUID, AuthorityState: "committed",
			AuthorityGeneration: 1, ClaimUID: intent.UID, ClaimOperationID: intent.OperationID,
			ClaimGeneration: 1, ClaimNamespaceUID: pending.NamespaceUID, ClaimState: "completed",
		})
		if i == 0 {
			evidence.APIProcesses = []productRecoveryAPIProcess{
				{ContainerID: "api-owned-a", ProcessInstanceID: "process-a", GraphQLResponseProcessInstanceID: "process-a",
					MetricsProcessInstanceID: "process-a", ContainerProcessInstanceID: "process-a", BuildID: revision,
					ConfigSHA256: configDigest, Owner: "owned-fixture", Live: true, StartedAt: base,
					ObservedAt: start.Add(time.Second)},
				{ContainerID: "api-owned-b", ProcessInstanceID: "process-b", GraphQLResponseProcessInstanceID: "process-b",
					MetricsProcessInstanceID: "process-b", ContainerProcessInstanceID: "process-b", BuildID: revision,
					ConfigSHA256: configDigest, Owner: "owned-fixture", Live: true, StartedAt: base,
					ObservedAt: start.Add(2 * time.Second)},
			}
		}
	}
	evidence.Recovery.Intents = append([]productRecoveryIntentObservation(nil), evidence.Recovery.Intents...)
	return pending, evidence, productRecoveryExpectations{SourceRevision: revision, ConfigSHA256: configDigest, ScyllaBuildID: scyllaBuild}
}

func marshalProductRecoveryFixture(t *testing.T, pending productPendingIntentReceipt, evidence productRecoveryEvidence) ([]byte, []byte) {
	t.Helper()
	pendingJSON, err := json.Marshal(pending)
	require.NoError(t, err)
	evidence.PendingReceipt = productPendingIntentReceipt{}
	observationsJSON, err := json.Marshal(evidence)
	require.NoError(t, err)
	return pendingJSON, observationsJSON
}

func TestProductRecoveryEvidenceCollectorProducesVersionedReceipt(t *testing.T) {
	pending, evidence, expected := productRecoveryFixture()
	pendingJSON, observationsJSON := marshalProductRecoveryFixture(t, pending, evidence)
	receipt, err := collectProductRecoveryEvidence(pendingJSON, observationsJSON, expected)
	require.NoError(t, err)
	var decoded productRecoveryEvidence
	require.NoError(t, decodeStrictJSON(receipt, &decoded))
	require.Equal(t, productRecoverySchema, decoded.Schema)
	require.Equal(t, "offline-validation", decoded.Source)
	require.True(t, decoded.NonDeployed)
	require.False(t, decoded.DeployedProof)
	require.Equal(t, productRecoveryPending, len(decoded.PendingReceipt.Intents))
	require.Equal(t, productRecoveryPending, len(decoded.Recovery.Intents))
	var receiptFields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(receipt, &receiptFields))
	var apiProcesses []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(receiptFields["apiProcesses"], &apiProcesses))
	require.Len(t, apiProcesses, 2)
	for _, field := range []string{
		"processInstanceID",
		"graphqlResponseProcessInstanceID",
		"metricsProcessInstanceID",
		"containerProcessInstanceID",
	} {
		require.NotEmpty(t, apiProcesses[0][field], "canonical API process receipt field %s is required", field)
	}
	require.NotContains(t, apiProcesses[0], "processID")
}

func TestProductRecoveryEvidenceAllowsIndependentClaimAndAuthorityGenerations(t *testing.T) {
	pending, evidence, expected := productRecoveryFixture()
	evidence.Recovery.Intents[0].ClaimGeneration = 3
	evidence.Recovery.Intents[0].AuthorityGeneration = 7
	pendingJSON, observationsJSON := marshalProductRecoveryFixture(t, pending, evidence)
	_, err := collectProductRecoveryEvidence(pendingJSON, observationsJSON, expected)
	require.NoError(t, err)
}

func TestProductRecoveryEvidenceRejectsIntegerResidue(t *testing.T) {
	pending, evidence, expected := productRecoveryFixture()
	pendingJSON, observationsJSON := marshalProductRecoveryFixture(t, pending, evidence)
	var document map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(observationsJSON, &document))
	var recovery map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(document["recovery"], &recovery))
	var intents []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(recovery["intents"], &intents))
	intents[0]["residue"] = json.RawMessage(`1`)
	recovery["intents"], _ = json.Marshal(intents)
	document["recovery"], _ = json.Marshal(recovery)
	observationsJSON, _ = json.Marshal(document)
	_, err := collectProductRecoveryEvidence(pendingJSON, observationsJSON, expected)
	require.ErrorContains(t, err, "decode recovery observations")
}

// TestProductRecoveryEvidenceCollectorFromFiles is the private verifier hook
// used by the existing product/listing capacity selector when both receipts
// are supplied. Without the opt-in paths it remains a local-only skipped test.
func TestProductRecoveryEvidenceCollectorFromFiles(t *testing.T) {
	pendingPath := os.Getenv("PRODUCT_RECOVERY_PENDING_RECEIPT_FILE")
	observationsPath := os.Getenv("PRODUCT_RECOVERY_OBSERVATIONS_FILE")
	if pendingPath == "" && observationsPath == "" {
		t.Skip("no Product recovery receipts supplied")
	}
	require.NotEmpty(t, pendingPath)
	require.NotEmpty(t, observationsPath)
	evidenceDir := os.Getenv("CAPACITY_EVIDENCE_DIR")
	outputPath := os.Getenv("PRODUCT_RECOVERY_EVIDENCE_OUTPUT_FILE")
	require.NotEmpty(t, evidenceDir)
	if outputPath == "" {
		outputPath = filepath.Join(evidenceDir, "product-recovery-evidence.json")
	}
	assertPathInside(t, evidenceDir, outputPath)

	pendingJSON := readBoundedRegularFile(t, pendingPath, 2<<20)
	observationsJSON := readBoundedRegularFile(t, observationsPath, 8<<20)
	expected := productRecoveryExpectations{
		SourceRevision: os.Getenv("PRODUCT_RECOVERY_EXPECTED_SOURCE_REVISION"),
		ConfigSHA256:   os.Getenv("PRODUCT_RECOVERY_EXPECTED_CONFIG_SHA256"),
		ScyllaBuildID:  os.Getenv("PRODUCT_RECOVERY_EXPECTED_SCYLLA_BUILD"),
	}
	var receipt []byte
	var err error
	if os.Getenv("PRODUCT_RECOVERY_LIVE_CAPTURE") == "1" {
		var declared productRecoveryEvidence
		require.NoError(t, decodeStrictJSON(observationsJSON, &declared))
		probeOptions := t027NativeProbeOptions{
			KeyspaceReceiptPath: os.Getenv("CHAOS_PRODUCT_KEYSPACE_RECEIPT"),
			IntentsPath:         pendingPath, ScyllaAddress: os.Getenv("GITSTORE_TEST_SCYLLA_ADDR"),
			ExpectedScyllaBuild: expected.ScyllaBuildID, ExpectedOwner: declared.Ownership.Owner,
			OwnershipLabel: declared.Ownership.OwnershipLabel, ContainerID: declared.Ownership.ContainerID,
		}
		receipt, err = finalizeCapturedProductRecoveryEvidence(t.Context(), pendingJSON, observationsJSON, expected, productLiveCaptureReceipt{}, probeOptions)
	} else {
		t.Fatal("file collector requires PRODUCT_RECOVERY_LIVE_CAPTURE=1 and a collector-owned physical run")
	}
	require.NoError(t, err)
	file, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err, "recovery evidence output must be new")
	_, writeErr := file.Write(receipt)
	closeErr := file.Close()
	require.NoError(t, writeErr)
	require.NoError(t, closeErr)
}

func readBoundedRegularFile(t *testing.T, path string, maxBytes int64) []byte {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "receipt inputs must be regular files")
	require.LessOrEqual(t, info.Size(), maxBytes, "receipt input exceeded its bound")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func assertPathInside(t *testing.T, directory, path string) {
	t.Helper()
	root, err := filepath.Abs(directory)
	require.NoError(t, err)
	file, err := filepath.Abs(path)
	require.NoError(t, err)
	rel, err := filepath.Rel(root, file)
	require.NoError(t, err)
	require.NotEqual(t, "..", rel)
	require.False(t, strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func TestProductRecoveryLiveFinalizerRejectsCallerSuppliedDeployedState(t *testing.T) {
	pending, evidence, expected := productRecoveryFixture()
	evidence.StateCapture = &t027RecoveryStateObservation{
		Source: t027LiveStateSourceLive, NamespaceUID: evidence.NamespaceUID, Keyspace: evidence.Keyspace,
	}
	pendingJSON, observationsJSON := marshalProductRecoveryFixture(t, pending, evidence)
	_, err := finalizeCapturedProductRecoveryEvidence(t.Context(), pendingJSON, observationsJSON, expected,
		productLiveCaptureReceipt{}, t027NativeProbeOptions{})
	require.ErrorContains(t, err, "caller-supplied observations cannot declare evidence or state-capture provenance")
}

func TestProductRecoveryEvidenceCollectorAcceptsGeneratorContainerReceipt(t *testing.T) {
	pending, evidence, expected := productRecoveryFixture()
	pending.ContainerReceipt = json.RawMessage(`{"containerID":"scylla-owned-1","containerName":"gitstore-owned-scylla","ownershipLabel":"com.docker.compose.project","owner":"owned-fixture","role":"scylla","verifiedAt":"2026-12-01T10:00:00Z"}`)
	digest := jsonDigest(pending.ContainerReceipt)
	evidence.Ownership.ContainerReceiptSHA256 = digest
	evidence.Fault.ContainerReceiptSHA256 = digest
	pendingJSON, observationsJSON := marshalProductRecoveryFixture(t, pending, evidence)
	_, err := collectProductRecoveryEvidence(pendingJSON, observationsJSON, expected)
	require.NoError(t, err)
}

func TestProductRecoveryEvidenceCollectorRejectsInvalidProofs(t *testing.T) {
	pending, evidence, expected := productRecoveryFixture()
	validPending, validEvidence := marshalProductRecoveryFixture(t, pending, evidence)
	_, err := collectProductRecoveryEvidence(validPending, validEvidence, expected)
	require.NoError(t, err)

	cases := map[string]struct {
		mutatePending  func(*productPendingIntentReceipt)
		mutateEvidence func(*productRecoveryEvidence)
	}{
		"caller claims deployed": {mutateEvidence: func(e *productRecoveryEvidence) { e.Source = "live-capture"; e.DeployedProof = true }},
		"caller state capture claims deployed": {mutateEvidence: func(e *productRecoveryEvidence) {
			e.StateCapture = &t027RecoveryStateObservation{Source: t027LiveStateSourceLive, NamespaceUID: e.NamespaceUID, Keyspace: e.Keyspace}
		}},
		"duplicate pending UIDs":      {mutatePending: func(p *productPendingIntentReceipt) { p.Intents[1].UID = p.Intents[0].UID }},
		"missing pending UIDs":        {mutatePending: func(p *productPendingIntentReceipt) { p.Intents = p.Intents[:999] }},
		"fake pending count":          {mutatePending: func(p *productPendingIntentReceipt) { p.Count = 999 }},
		"fake count without full set": {mutatePending: func(p *productPendingIntentReceipt) { p.Intents = p.Intents[:999] }},
		"stale namespace":             {mutateEvidence: func(e *productRecoveryEvidence) { e.Recovery.Intents[0].AuthorityNamespaceUID = "old-namespace-uid" }},
		"process identity mismatch": {mutateEvidence: func(e *productRecoveryEvidence) {
			e.APIProcesses[0].GraphQLResponseProcessInstanceID = "other-process"
		}},
		"missing process identity": {mutateEvidence: func(e *productRecoveryEvidence) {
			e.APIProcesses[0].ProcessInstanceID = ""
		}},
		"missing GraphQL response identity": {mutateEvidence: func(e *productRecoveryEvidence) {
			e.APIProcesses[0].GraphQLResponseProcessInstanceID = ""
		}},
		"missing metrics identity": {mutateEvidence: func(e *productRecoveryEvidence) {
			e.APIProcesses[0].MetricsProcessInstanceID = ""
		}},
		"missing container identity": {mutateEvidence: func(e *productRecoveryEvidence) {
			e.APIProcesses[0].ContainerProcessInstanceID = ""
		}},
		"process build mismatch": {mutateEvidence: func(e *productRecoveryEvidence) { e.APIProcesses[1].BuildID = strings.Repeat("9", 40) }},
		"configuration mismatch": {mutateEvidence: func(e *productRecoveryEvidence) { e.APIProcesses[1].ConfigSHA256 = strings.Repeat("9", 64) }},
		"Scylla build mismatch":  {mutateEvidence: func(e *productRecoveryEvidence) { e.Scylla.BuildID = "other-scylla-build" }},
		"recovery time overrun": {mutateEvidence: func(e *productRecoveryEvidence) {
			e.Recovery.CompletedAt = e.RecoveryStartAt.Add(productRecoveryWindow + time.Second)
		}},
		"wrong claim operation":         {mutateEvidence: func(e *productRecoveryEvidence) { e.Recovery.Intents[0].ClaimOperationID = "stale-operation" }},
		"pending residue":               {mutateEvidence: func(e *productRecoveryEvidence) { e.Recovery.PendingRemaining = 1 }},
		"unowned keyspace":              {mutateEvidence: func(e *productRecoveryEvidence) { e.Ownership.Keyspace = "operator-keyspace" }},
		"foreign container receipt":     {mutateEvidence: func(e *productRecoveryEvidence) { e.Fault.ContainerReceiptSHA256 = strings.Repeat("1", 64) }},
		"fault point mismatch":          {mutateEvidence: func(e *productRecoveryEvidence) { e.Fault.FaultPoint = "another-fault" }},
		"activation not ready":          {mutateEvidence: func(e *productRecoveryEvidence) { e.Activation.NamespaceFencesReady = false }},
		"database unhealthy":            {mutateEvidence: func(e *productRecoveryEvidence) { e.DatabaseHealth[1].Healthy = false }},
		"nonmonotonic database samples": {mutateEvidence: func(e *productRecoveryEvidence) { e.DatabaseHealth[1].ObservedAt = e.DatabaseHealth[0].ObservedAt }},
		"missing recovered UID":         {mutateEvidence: func(e *productRecoveryEvidence) { e.Recovery.Intents = e.Recovery.Intents[:999] }},
		"duplicate recovered UID":       {mutateEvidence: func(e *productRecoveryEvidence) { e.Recovery.Intents[1].UID = e.Recovery.Intents[0].UID }},
		"missing terminal restoration":  {mutateEvidence: func(e *productRecoveryEvidence) { e.TerminalRestoration.KeyspacePreserved = false }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p, e, exp := productRecoveryFixture()
			if tc.mutatePending != nil {
				tc.mutatePending(&p)
			}
			if tc.mutateEvidence != nil {
				tc.mutateEvidence(&e)
			}
			pJSON, eJSON := marshalProductRecoveryFixture(t, p, e)
			_, err := collectProductRecoveryEvidence(pJSON, eJSON, exp)
			require.Error(t, err)
		})
	}

	badJSON := append(slices.Clone(validPending), []byte(` {"schema":"t027.pending-intents/v1"}`)...)
	_, err = collectProductRecoveryEvidence(badJSON, validEvidence, expected)
	require.ErrorContains(t, err, "multiple JSON values")
	_, err = collectProductRecoveryEvidence(validPending, validEvidence, productRecoveryExpectations{
		SourceRevision: strings.Repeat("9", 40), ConfigSHA256: expected.ConfigSHA256, ScyllaBuildID: expected.ScyllaBuildID,
	})
	require.Error(t, err)
}
