// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const variantCapacitySizeValues = 9

// variantCapacityScaleFromConfig applies the lifecycle driver's duration and
// observer settings plus explicit scenario overrides to the mode's scale. The
// result is validated, so a production run below the Q-067 floor fails fast.
func variantCapacityScaleFromConfig(t *testing.T, cfg repositoryCapacityConfig) variantCapacityScale {
	t.Helper()
	scale := variantCapacityScaleFor(cfg.mode)
	scale.duration, scale.observers = cfg.duration, cfg.subscribers
	for name, target := range map[string]*int{
		"PRODUCTS": &scale.products, "VARIANTS": &scale.variants, "FAMILY": &scale.familySize,
		"AUTHORS": &scale.authors, "PUSHES_PER_SECOND": &scale.pushesPerSecond,
		"DOCUMENTS_PER_PUSH": &scale.documentsPerPush, "MUTATIONS_PER_SECOND": &scale.mutationsPerSecond,
	} {
		*target = capacityEnvInt(t, "REPOSITORY_CAPACITY_VARIANT_"+name, *target)
	}
	scale.doubleLoadDuration = capacityEnvDuration(t, "REPOSITORY_CAPACITY_VARIANT_DOUBLE_LOAD", scale.doubleLoadDuration)
	require.NoError(t, validateVariantCapacityScale(cfg.mode, scale))
	require.LessOrEqual(t, scale.authors, cfg.resourcePool, "each author needs its own Repository from the pool")
	return scale
}

type variantCapacityWorker struct {
	directory string
	mu        sync.Mutex
}

func (w *variantCapacityWorker) push(ctx context.Context, token string, files map[string]string, message string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for path, content := range files {
		full := filepath.Join(w.directory, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			return err
		}
	}
	for _, args := range [][]string{{"add", "--", "."}, {"commit", "--quiet", "-m", message}} {
		if _, err := secretCapacityGit(ctx, w.directory, "", args...); err != nil {
			return err
		}
	}
	if os.Getenv("REPOSITORY_CAPACITY_DEBUG_ERRORS") == "1" {
		return variantCapacityPushWithDetail(ctx, w.directory, token)
	}
	_, err := secretCapacityGit(ctx, w.directory, token, "push", "--quiet", "origin", "HEAD:refs/heads/main")
	return err
}

// variantCapacityPushWithDetail is the opt-in diagnostic push: it returns a
// bounded excerpt of Git's own rejection text, never request content.
func variantCapacityPushWithDetail(ctx context.Context, directory, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "git", "push", "origin", "HEAD:refs/heads/main")
	command.Dir = directory
	command.Env = append(command.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=",
		"GIT_CONFIG_KEY_1=http.extraHeader", "GIT_CONFIG_VALUE_1=Authorization: Bearer "+token)
	output, err := command.CombinedOutput()
	if err == nil {
		return nil
	}
	text := strings.ReplaceAll(string(output), token, "<token>")
	if len(text) > 1500 {
		text = text[:1500]
	}
	return fmt.Errorf("git push failed: %w: %s", err, text)
}

type variantCapacityDriver struct {
	cfg      repositoryCapacityConfig
	scale    variantCapacityScale
	runID    string
	workers  []*variantCapacityWorker
	client   *http.Client
	mu       sync.Mutex
	oracle   *variantCapacityOracle
	uids     map[string]string
	created  []string // Admin-created variants eligible for deletion
	samples  map[string]bool
	skuSeq   atomic.Int64
	counters struct{ pushOffered, pushAdmitted, pushMissed, pushBackpressured, mutOffered, mutMissed atomic.Int64 }
}

func variantCapacitySKU(runID string, n int64) string { return fmt.Sprintf("SKU-%s-%d", runID, n) }
func variantCapacityPrice(n int64) string             { return fmt.Sprintf("%d.99", n%1000) }

func variantCapacityVariantDoc(name, namespace, product, sku, size, price string) string {
	skuLine := ""
	if sku != "" {
		skuLine = "  sku: " + sku + "\n"
	}
	return fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: %s
  namespace: %s
spec:
  title: %s
%s  productRef:
    name: %s
  selectedOptions:
  - optionKey: size
    valueKey: %s
  pricing:
    priceSet:
      name: retail
      prices:
      - name: base
        currencyCode: USD
        amount: "%s"
        strategy:
          type: Fixed
        eligibility:
          operator: All
          constraints:
          - expression: 'region.code == "US"'
---
Capacity variant.
`, name, namespace, name, skuLine, product, size, price)
}

func variantCapacitySizes() []string {
	sizes := make([]string, variantCapacitySizeValues)
	for i := range sizes {
		sizes[i] = "s" + strconv.Itoa(i+1)
	}
	return sizes
}

// batchDocuments renders one Product and up to documentsPerPush-1 variants of
// it, recording each expectation before the push so no accepted write is
// untracked.
func (d *variantCapacityDriver) batchDocuments(prefix string, sequence int64, documents int) map[string]string {
	product := fmt.Sprintf("%s-p%d", prefix, sequence)
	files := map[string]string{
		"products/" + product + ".md": scenarioProduct(product, d.cfg.namespace, []scenarioOption{{"size", variantCapacitySizes()}}),
	}
	sizes := variantCapacitySizes()
	for i := 0; i < documents-1 && i < len(sizes); i++ {
		n := d.skuSeq.Add(1)
		name := fmt.Sprintf("%s-v%d", product, i)
		sku, price := variantCapacitySKU(d.runID, n), variantCapacityPrice(n)
		files["variants/"+name+".md"] = variantCapacityVariantDoc(name, d.cfg.namespace, product, sku, sizes[i], price)
		d.mu.Lock()
		d.oracle.expectCreate(name, product, sku, price)
		d.mu.Unlock()
	}
	return files
}

// fail counts an unexpected failure and keeps a few distinct sample messages so
// a receipt can say why, without recording request content.
func (d *variantCapacityDriver) fail(kind string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.oracle.recordOutcome(variantOutcomeUnexpectedFailure)
	text := kind + ": " + err.Error()
	if len(text) > 240 {
		text = text[:240]
	}
	if d.samples == nil {
		d.samples = map[string]bool{}
	}
	if len(d.samples) < 8 {
		d.samples[text] = true
	}
}

func (d *variantCapacityDriver) record(outcome variantCapacityOutcome) {
	d.mu.Lock()
	d.oracle.recordOutcome(outcome)
	d.mu.Unlock()
}

// prepareVariantCapacityDriver clones one Repository per author and seeds the
// dataset: ordinary Product/Variant pairs plus one family Product whose option
// grid yields familySize variants.
func prepareVariantCapacityDriver(t *testing.T, cfg repositoryCapacityConfig, poolPrefix, runID string) *variantCapacityDriver {
	t.Helper()
	scale := variantCapacityScaleFromConfig(t, cfg)
	gitURL := strings.TrimRight(os.Getenv("GIT_URL"), "/")
	require.NotEmpty(t, gitURL, "GIT_URL must name the singleton Git service")
	d := &variantCapacityDriver{cfg: cfg, scale: scale, runID: runID, client: &http.Client{Timeout: 30 * time.Second},
		oracle: newVariantCapacityOracle(), uids: make(map[string]string)}
	root := t.TempDir()
	for i := range scale.authors {
		directory := filepath.Join(root, "author-"+strconv.Itoa(i))
		remote := fmt.Sprintf("%s/%s/%s%d.git", gitURL, cfg.namespace, poolPrefix, i+1)
		_, err := secretCapacityGit(t.Context(), root, cfg.token, "clone", "--quiet", "--no-tags", "--", remote, directory)
		require.NoError(t, err)
		for _, setting := range [][2]string{{"user.name", "GitStore Capacity"}, {"user.email", "capacity@gitstore.dev"},
			{"commit.gpgSign", "false"}, {"core.hooksPath", os.DevNull}} {
			_, err := secretCapacityGit(t.Context(), directory, "", "config", setting[0], setting[1])
			require.NoError(t, err)
		}
		d.workers = append(d.workers, &variantCapacityWorker{directory: directory})
	}
	d.seed(t)
	return d
}

func (d *variantCapacityDriver) seed(t *testing.T) {
	t.Helper()
	// The family Product is a color-by-size grid; its variants are seeded in
	// pushes of documentsPerPush documents.
	side := int(math.Ceil(math.Sqrt(float64(d.scale.familySize))))
	family := "fam-" + d.runID
	colors := make([]string, side)
	sizes := make([]string, side)
	for i := range side {
		colors[i], sizes[i] = "c"+strconv.Itoa(i+1), "z"+strconv.Itoa(i+1)
	}
	docs := map[string]string{"products/" + family + ".md": scenarioProduct(family, d.cfg.namespace,
		[]scenarioOption{{"color", colors}, {"size", sizes}})}
	require.NoError(t, d.workers[0].push(t.Context(), d.cfg.token, docs, "family product"))
	pending := map[string]string{}
	flush := func(worker int) {
		if len(pending) == 0 {
			return
		}
		require.NoError(t, d.workers[worker%len(d.workers)].push(t.Context(), d.cfg.token, pending, "seed"))
		pending = map[string]string{}
	}
	push := 0
	for i := 0; i < d.scale.familySize; i++ {
		n := d.skuSeq.Add(1)
		name := fmt.Sprintf("%s-m%d", family, i)
		sku, price := variantCapacitySKU(d.runID, n), variantCapacityPrice(n)
		pending["variants/"+name+".md"] = strings.Replace(
			variantCapacityVariantDoc(name, d.cfg.namespace, family, sku, "z"+strconv.Itoa(i%side+1), price),
			"  - optionKey: size\n    valueKey: z"+strconv.Itoa(i%side+1),
			"  - optionKey: color\n    valueKey: c"+strconv.Itoa(i/side%side+1)+"\n  - optionKey: size\n    valueKey: z"+strconv.Itoa(i%side+1), 1)
		d.oracle.expectCreate(name, family, sku, price)
		if len(pending) >= d.scale.documentsPerPush {
			flush(push)
			push++
		}
	}
	flush(push)
	for sequence := int64(0); int(sequence)*(variantCapacitySizeValues) < d.scale.variants-d.scale.familySize; sequence++ {
		files := d.batchDocuments("seed-"+d.runID, sequence, min(d.scale.documentsPerPush, variantCapacitySizeValues+1))
		require.NoError(t, d.workers[int(sequence)%len(d.workers)].push(t.Context(), d.cfg.token, files, "seed"))
	}
}

// graphql sends one Admin request through the given API and decodes the data.
func (d *variantCapacityDriver) graphql(ctx context.Context, endpoint, query string, variables map[string]any, out any) error {
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(endpoint, "/")+"/admin/graphql", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.cfg.token)
	response, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusTooManyRequests {
		return errVariantCapacityThrottled
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", response.Status)
	}
	var envelope struct {
		Data   json.RawMessage   `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return errors.New("invalid GraphQL response")
	}
	if len(envelope.Errors) != 0 {
		return fmt.Errorf("GraphQL returned %d operation errors", len(envelope.Errors))
	}
	if out != nil {
		return json.Unmarshal(envelope.Data, out)
	}
	return nil
}

// errVariantCapacityThrottled is the server's operation admission refusing a
// read; polling callers wait and retry rather than count it as a failure.
var errVariantCapacityThrottled = errors.New("operation admission throttled the request")

// errExpectedRejection marks an Admin write the scenario deliberately sends
// to prove conflict handling; it is counted separately from failures.
var errExpectedRejection = errors.New("expected rejection")

func (d *variantCapacityDriver) mutate(ctx context.Context, sequence int64) {
	endpoint := d.cfg.apiA
	if sequence%2 == 1 {
		endpoint = d.cfg.apiB
	}
	family := "fam-" + d.runID
	switch sequence % 4 {
	case 0: // create a fresh keyed variant with a unique SKU on a new Product
		n := d.skuSeq.Add(1)
		product := fmt.Sprintf("adm-%s-p%d", d.runID, n)
		files := map[string]string{"products/" + product + ".md": scenarioProduct(product, d.cfg.namespace, []scenarioOption{{"size", variantCapacitySizes()}})}
		if err := d.workers[int(n)%len(d.workers)].push(ctx, d.cfg.token, files, "admin parent"); err != nil {
			d.fail("admin parent push", err)
			return
		}
		name, sku := fmt.Sprintf("%s-av%d", product, n), variantCapacitySKU(d.runID, n)
		err := d.createVariant(ctx, endpoint, name, product, sku, "s1")
		d.finish(err, name, product, sku, "")
	case 1: // duplicate SKU: a deliberate conflict that must be rejected
		// The first seeded family variant owns SKU 1, so the conflict is certain.
		sku := variantCapacitySKU(d.runID, 1)
		err := d.createVariant(ctx, endpoint, fmt.Sprintf("dup-%s-%d", d.runID, sequence), family, sku, "z1")
		if err == nil {
			d.fail("duplicate sku", errors.New("a duplicate SKU was accepted"))
			return
		}
		d.record(variantOutcomeExpectedRejection)
	case 2: // delete an Admin-created variant
		d.mu.Lock()
		var name string
		if len(d.created) > 0 {
			name, d.created = d.created[0], d.created[1:]
		}
		d.mu.Unlock()
		if name == "" {
			d.record(variantOutcomeAccepted)
			return
		}
		if err := d.deleteVariant(ctx, endpoint, name); err != nil {
			d.fail("admin delete", err)
			return
		}
		d.mu.Lock()
		d.oracle.expectDelete(name)
		d.mu.Unlock()
		d.record(variantOutcomeAccepted)
	default: // SKU-less variant authored through Admin
		n := d.skuSeq.Add(1)
		product := fmt.Sprintf("adm-%s-p%d", d.runID, n)
		files := map[string]string{"products/" + product + ".md": scenarioProduct(product, d.cfg.namespace, []scenarioOption{{"size", variantCapacitySizes()}})}
		if err := d.workers[int(n)%len(d.workers)].push(ctx, d.cfg.token, files, "admin parent"); err != nil {
			d.fail("admin parent push", err)
			return
		}
		name := fmt.Sprintf("%s-nv%d", product, n)
		err := d.createVariant(ctx, endpoint, name, product, "", "s2")
		d.finish(err, name, product, "", "")
	}
}

// finish records an Admin create that, when accepted, carries no authored price.
func (d *variantCapacityDriver) finish(err error, name, product, sku, price string) {
	if err != nil {
		d.fail("admin create", err)
		return
	}
	d.mu.Lock()
	d.oracle.expectCreate(name, product, sku, price)
	d.created = append(d.created, name)
	d.mu.Unlock()
	d.record(variantOutcomeAccepted)
}

func (d *variantCapacityDriver) createVariant(ctx context.Context, endpoint, name, product, sku, size string) error {
	spec := map[string]any{
		"title": name, "productRef": map[string]any{"name": product},
		"selectedOptions": []map[string]any{{"optionKey": "size", "valueKey": size}},
	}
	if sku != "" {
		spec["sku"] = sku
	}
	return d.graphql(ctx, endpoint, `mutation($input: CreateProductVariantInput!) { createProductVariant(input: $input) { productVariant { metadata { uid } } } }`,
		map[string]any{"input": map[string]any{"metadata": map[string]any{"name": name, "namespace": d.cfg.namespace}, "spec": spec}}, nil)
}

func (d *variantCapacityDriver) deleteVariant(ctx context.Context, endpoint, name string) error {
	var read struct {
		ProductVariant struct{ ID string } `json:"productVariant"`
	}
	if err := d.graphql(ctx, endpoint, `query($ns: String!, $name: String!) { productVariant(by:{namespacePath:{namespace:$ns,name:$name}}) { id } }`,
		map[string]any{"ns": d.cfg.namespace, "name": name}, &read); err != nil {
		return err
	}
	return d.graphql(ctx, endpoint, `mutation($input: DeleteProductVariantInput!) { deleteProductVariant(input: $input) { outcome } }`,
		map[string]any{"input": map[string]any{"id": read.ProductVariant.ID}}, nil)
}

// runLoad offers pushes and Admin mutations on absolute schedules for d and
// counts missed schedules and backpressure rather than catching up.
func (d *variantCapacityDriver) runLoad(ctx context.Context, multiplier int, window time.Duration) {
	var wg sync.WaitGroup
	busy := make([]atomic.Bool, len(d.workers))
	start := time.Now()
	var pushSeq, mutSeq atomic.Int64
	schedule := func(perSecond int, offer func(offered int64, late bool)) {
		interval := time.Second / time.Duration(perSecond*multiplier)
		for i := int64(0); ; i++ {
			due := start.Add(time.Duration(i) * interval)
			if due.After(start.Add(window)) || ctx.Err() != nil {
				return
			}
			if wait := time.Until(due); wait > 0 {
				select {
				case <-time.After(wait):
				case <-ctx.Done():
					return
				}
			}
			offer(i, time.Since(due) > interval)
		}
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		schedule(d.scale.pushesPerSecond, func(_ int64, late bool) {
			d.counters.pushOffered.Add(1)
			if late {
				d.counters.pushMissed.Add(1)
			}
			sequence := pushSeq.Add(1)
			worker := int(sequence) % len(d.workers)
			if !busy[worker].CompareAndSwap(false, true) {
				d.counters.pushBackpressured.Add(1)
				d.record(variantOutcomeBackpressure)
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer busy[worker].Store(false)
				files := d.batchDocuments(fmt.Sprintf("ld%d-%s", multiplier, d.runID), sequence, d.scale.documentsPerPush)
				if err := d.workers[worker].push(ctx, d.cfg.token, files, "load"); err != nil {
					d.fail("load push", err)
					// The documents never reached the store, so do not expect them.
					d.mu.Lock()
					for path := range files {
						if name, ok := strings.CutPrefix(path, "variants/"); ok {
							d.oracle.forget(strings.TrimSuffix(name, ".md"))
						}
					}
					d.mu.Unlock()
					return
				}
				d.counters.pushAdmitted.Add(1)
				d.record(variantOutcomeAccepted)
			}()
		})
	}()
	go func() {
		defer wg.Done()
		schedule(d.scale.mutationsPerSecond, func(_ int64, late bool) {
			d.counters.mutOffered.Add(1)
			if late {
				d.counters.mutMissed.Add(1)
			}
			sequence := mutSeq.Add(1)
			wg.Add(1)
			go func() { defer wg.Done(); d.mutate(ctx, sequence) }()
		})
	}()
	wg.Wait()
}

// observe reads every Variant visible through one API as stored domain state.
func (d *variantCapacityDriver) observe(ctx context.Context, endpoint string) ([]variantCapacityObservation, error) {
	var all []variantCapacityObservation
	after := ""
	for {
		var page struct {
			ProductVariants struct {
				Edges []struct {
					Node struct {
						Metadata struct{ Name, UID string }
						Spec     struct {
							SKU        *string
							ProductRef struct{ Name string }
							Pricing    *struct {
								PriceSet *struct{ Prices []struct{ Amount string } }
							}
						}
						Status *struct {
							Conditions []struct{ Type, Status, Reason string }
						}
					}
				}
				PageInfo struct {
					HasNextPage bool
					EndCursor   *string
				}
			} `json:"productVariants"`
		}
		vars := map[string]any{"ns": d.cfg.namespace}
		if after != "" {
			vars["after"] = after
		}
		if err := d.graphql(ctx, endpoint, `query($ns: String!, $after: String) {
			productVariants(namespace: $ns, first: 5, after: $after) {
				edges { node { metadata { name uid } spec { sku productRef { name } pricing { priceSet { prices { amount } } } } status { conditions { type status reason } } } }
				pageInfo { hasNextPage endCursor }
			}}`, vars, &page); err != nil {
			return nil, err
		}
		for _, edge := range page.ProductVariants.Edges {
			node := edge.Node
			obs := variantCapacityObservation{Name: node.Metadata.Name, UID: node.Metadata.UID, Parent: node.Spec.ProductRef.Name}
			if node.Spec.SKU != nil {
				obs.SKU = *node.Spec.SKU
			}
			if p := node.Spec.Pricing; p != nil && p.PriceSet != nil && len(p.PriceSet.Prices) > 0 {
				obs.Price = p.PriceSet.Prices[0].Amount
			}
			if node.Status != nil {
				for _, c := range node.Status.Conditions {
					if c.Type == "ProductResolved" && strings.EqualFold(c.Status, "TRUE") {
						obs.ParentResolved = true
					}
					obs.Conditions += c.Type + "=" + c.Status + "/" + c.Reason + " "
				}
			}
			all = append(all, obs)
		}
		if !page.ProductVariants.PageInfo.HasNextPage || page.ProductVariants.PageInfo.EndCursor == nil {
			return all, nil
		}
		after = *page.ProductVariants.PageInfo.EndCursor
	}
}

// variantCapacityRetryable reports whether a read may be retried: the server
// throttled it, or the replica it reached is restarting (the lifecycle run
// replaces one API on purpose).
func variantCapacityRetryable(err error) bool {
	if err == nil {
		return false
	}
	var netErr net.Error
	return errors.Is(err, errVariantCapacityThrottled) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.As(err, &netErr) || strings.HasPrefix(err.Error(), "HTTP 50")
}

// observeWithBackoff retries a throttled read with a growing pause, bounded so
// a genuinely refusing server still fails the run.
func (d *variantCapacityDriver) observeWithBackoff(ctx context.Context, endpoint string) ([]variantCapacityObservation, error) {
	pause := 2 * time.Second
	for attempt := 0; ; attempt++ {
		observed, err := d.observe(ctx, endpoint)
		if !variantCapacityRetryable(err) || attempt >= 30 {
			return observed, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pause):
		}
		pause = min(pause*3/2, 15*time.Second)
	}
}

// verify waits for convergence, then requires both APIs to expose exactly the
// oracle's expected domain state, and writes the receipt.
func (d *variantCapacityDriver) verify(t *testing.T) {
	t.Helper()
	var violations []string
	deadline := time.Now().Add(10 * time.Minute)
	for {
		violations = violations[:0]
		var sets [2][]variantCapacityObservation
		for i, endpoint := range []string{d.cfg.apiA, d.cfg.apiB} {
			observed, err := d.observeWithBackoff(t.Context(), endpoint)
			require.NoError(t, err)
			sets[i] = observed
			d.mu.Lock()
			violations = append(violations, d.oracle.verify(observed, d.uids)...)
			d.mu.Unlock()
		}
		if len(sets[0]) != len(sets[1]) {
			violations = append(violations, fmt.Sprintf("APIs disagree: %d vs %d variants", len(sets[0]), len(sets[1])))
		}
		if len(violations) == 0 || time.Now().After(deadline) {
			if len(violations) != 0 {
				shown := 0
				for _, o := range sets[0] {
					if !o.ParentResolved && shown < 5 {
						t.Logf("unresolved variant %s (parent %s): %s", o.Name, o.Parent, strings.TrimSpace(o.Conditions))
						shown++
					}
				}
			}
			for _, o := range sets[0] {
				d.mu.Lock()
				d.uids[o.Name] = o.UID
				d.mu.Unlock()
			}
			d.writeReceipt(t, len(sets[0]), violations)
			break
		}
		time.Sleep(10 * time.Second)
	}
	require.Empty(t, violations, "variant domain oracle violations")
	require.Zero(t, d.oracle.unexpectedFailures(), "unexpected variant workload failures")
}

func (d *variantCapacityDriver) sampleList() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	list := make([]string, 0, len(d.samples))
	for text := range d.samples {
		list = append(list, text)
	}
	sort.Strings(list)
	return list
}

func (d *variantCapacityDriver) writeReceipt(t *testing.T, observed int, violations []string) {
	t.Helper()
	dir := os.Getenv("CAPACITY_EVIDENCE_DIR")
	if dir == "" {
		return
	}
	dir = filepath.Join(dir, "product-variant")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	receipt := map[string]any{
		"component": "product-variant-capacity/v1", "runId": os.Getenv("CAPACITY_RUN_ID"), "mode": d.cfg.mode,
		"certifiesQ067": variantCapacityCertifies(d.cfg.mode, d.scale) && len(violations) == 0 && d.oracle.unexpectedFailures() == 0,
		"scale": map[string]any{
			"products": d.scale.products, "variants": d.scale.variants, "familySize": d.scale.familySize,
			"observers": d.scale.observers, "authors": d.scale.authors,
			"pushesPerSecond": d.scale.pushesPerSecond, "documentsPerPush": d.scale.documentsPerPush,
			"mutationsPerSecond": d.scale.mutationsPerSecond,
			"durationSeconds":    d.scale.duration.Seconds(), "doubleLoadSeconds": d.scale.doubleLoadDuration.Seconds(),
		},
		"dataset":  map[string]any{"expectedLive": len(d.oracle.expected), "observed": observed, "familySize": d.scale.familySize},
		"topology": map[string]any{"apis": 2, "controllers": 2, "namespace": d.cfg.namespace, "gitRevision": os.Getenv("CAPACITY_GIT_REVISION")},
		"offered": map[string]any{
			"pushes": d.counters.pushOffered.Load(), "pushesAdmitted": d.counters.pushAdmitted.Load(),
			"pushesMissed": d.counters.pushMissed.Load(), "pushesBackpressured": d.counters.pushBackpressured.Load(),
			"mutations": d.counters.mutOffered.Load(), "mutationsMissed": d.counters.mutMissed.Load(),
		},
		"outcomes": d.oracle.outcomes(), "violations": len(violations),
		"failureSamples": d.sampleList(),
	}
	payload, err := json.MarshalIndent(receipt, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "receipt.json"), payload, 0o600))
}
