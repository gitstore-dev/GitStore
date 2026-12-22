// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type testVariantCoverageGuard struct {
	capture func(context.Context, string) (repair.CoverageToken, error)
	check   func(context.Context, string, repair.CoverageToken) error
}

func (g testVariantCoverageGuard) CaptureCoverage(ctx context.Context, family string) (repair.CoverageToken, error) {
	return g.capture(ctx, family)
}

func (g testVariantCoverageGuard) CheckCoverage(ctx context.Context, family string, token repair.CoverageToken) error {
	return g.check(ctx, family, token)
}

func TestProductVariantPublicReadCoverageFence(t *testing.T) {
	token := repair.CoverageToken{Epoch: "generation/coverage", CycleID: "cycle"}
	generation := &productVariantProjectionControl{Generation: "generation", Coverage: "coverage"}
	for _, tc := range []struct {
		name        string
		change      func(*productVariantCoverageGuard, **productVariantCoverageGuard, *productVariantProjectionControl)
		captureErr  error
		checkErr    error
		controlErr  error
		wantErr     bool
		wantReading bool
	}{
		{name: "verified", wantReading: true},
		{name: "unavailable coverage", captureErr: repair.ErrNotReady, wantErr: true},
		{name: "wrong epoch", change: func(_ *productVariantCoverageGuard, _ **productVariantCoverageGuard, c *productVariantProjectionControl) {
			c.Coverage = "other"
		}, wantErr: true},
		{name: "invalidated while reading", checkErr: repair.ErrNotReady, wantErr: true, wantReading: true},
		{name: "generation changed while reading", controlErr: datastore.ErrConflict, wantErr: true, wantReading: true},
		{name: "guard replaced while reading", change: func(g *productVariantCoverageGuard, current **productVariantCoverageGuard, _ *productVariantProjectionControl) {
			*current = g
		}, wantErr: true, wantReading: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			control := *generation
			var checkToken repair.CoverageToken
			guard := &productVariantCoverageGuard{guard: testVariantCoverageGuard{
				capture: func(_ context.Context, family string) (repair.CoverageToken, error) {
					require.Equal(t, productVariantRepairFamily, family)
					return token, tc.captureErr
				},
				check: func(_ context.Context, family string, got repair.CoverageToken) error {
					require.Equal(t, productVariantRepairFamily, family)
					checkToken = got
					return tc.checkErr
				},
			}}
			current := guard
			if tc.name == "wrong epoch" {
				tc.change(guard, &current, &control)
			}
			reads := 0
			result, err := withProductVariantCoverage(t.Context(), func() *productVariantCoverageGuard { return current },
				func(context.Context) (*productVariantProjectionControl, error) { return &control, nil },
				func(_ context.Context, got *productVariantProjectionControl) error {
					require.Same(t, &control, got)
					if reads > 0 {
						return tc.controlErr
					}
					return nil
				}, func() ([]string, error) {
					reads++
					if tc.name == "guard replaced while reading" {
						tc.change(&productVariantCoverageGuard{guard: guard.guard}, &current, &control)
					}
					return []string{"must-not-leak-on-conflict"}, nil
				})
			if tc.wantErr {
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.Equal(t, []string{"must-not-leak-on-conflict"}, result)
				require.Equal(t, token, checkToken)
			}
			require.Equal(t, tc.wantReading, reads == 1)
		})
	}

	t.Run("no guard", func(t *testing.T) {
		_, err := withProductVariantCoverage(t.Context(), func() *productVariantCoverageGuard { return nil },
			func(context.Context) (*productVariantProjectionControl, error) {
				return nil, errors.New("must not read")
			},
			func(context.Context, *productVariantProjectionControl) error { return errors.New("must not check") },
			func() (bool, error) { t.Fatal("unverified read"); return false, nil })
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	})

	t.Run("public metadata without guard", func(t *testing.T) {
		result, err := (&scyllaDatastore{}).ListProductVariantMetadata(t.Context(), "", datastore.PageParams{First: 1})
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Nil(t, result)
	})

	t.Run("generation changes during final proof check", func(t *testing.T) {
		checks := 0
		guard := &productVariantCoverageGuard{guard: testVariantCoverageGuard{
			capture: func(context.Context, string) (repair.CoverageToken, error) { return token, nil },
			check:   func(context.Context, string, repair.CoverageToken) error { return nil },
		}}
		result, err := withProductVariantCoverage(t.Context(), func() *productVariantCoverageGuard { return guard },
			func(context.Context) (*productVariantProjectionControl, error) { return generation, nil },
			func(context.Context, *productVariantProjectionControl) error {
				checks++
				if checks == 3 {
					return datastore.ErrConflict
				}
				return nil
			}, func() ([]string, error) { return []string{"must-not-leak-on-conflict"}, nil })
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Nil(t, result)
	})

	t.Run("concurrent invalidation while page is in flight", func(t *testing.T) {
		var invalid atomic.Bool
		entered, resume := make(chan struct{}), make(chan struct{})
		guard := &productVariantCoverageGuard{guard: testVariantCoverageGuard{
			capture: func(context.Context, string) (repair.CoverageToken, error) { return token, nil },
			check: func(context.Context, string, repair.CoverageToken) error {
				if invalid.Load() {
					return repair.ErrNotReady
				}
				return nil
			},
		}}
		type outcome struct {
			rows []string
			err  error
		}
		done := make(chan outcome, 1)
		go func() {
			rows, err := withProductVariantCoverage(t.Context(), func() *productVariantCoverageGuard { return guard },
				func(context.Context) (*productVariantProjectionControl, error) { return generation, nil },
				func(context.Context, *productVariantProjectionControl) error { return nil },
				func() ([]string, error) {
					close(entered)
					<-resume
					return []string{"stale"}, nil
				})
			done <- outcome{rows, err}
		}()
		<-entered
		invalid.Store(true)
		close(resume)
		result := <-done
		require.ErrorIs(t, result.err, datastore.ErrProjectionNotReady)
		require.Nil(t, result.rows)
	})
}

func TestNamespaceVariantChildrenRequireCoverageForAbsence(t *testing.T) {
	page := func(count int) *datastore.ProductVariantMetadataPage {
		return &datastore.ProductVariantMetadataPage{PageResult: datastore.PageResult[datastore.ProductVariantMetadata]{
			Items: make([]*datastore.ProductVariantMetadata, count),
		}}
	}
	for _, tc := range []struct {
		name        string
		raw         *datastore.ProductVariantMetadataPage
		guarded     *datastore.ProductVariantMetadataPage
		rawErr      error
		guardErr    error
		wantErr     error
		wantGuarded bool
	}{
		{name: "positive blocks without coverage", raw: page(1), wantErr: datastore.ErrNamespaceNotEmpty},
		{name: "raw corruption blocks", rawErr: datastore.ErrRepairRequired, wantErr: datastore.ErrProjectionNotReady},
		{name: "absence needs coverage", raw: page(0), guardErr: datastore.ErrProjectionNotReady, wantErr: datastore.ErrProjectionNotReady, wantGuarded: true},
		{name: "positive on recheck blocks", raw: page(0), guarded: page(1), wantErr: datastore.ErrNamespaceNotEmpty, wantGuarded: true},
		{name: "verified absence", raw: page(0), guarded: page(0), wantGuarded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guarded := false
			err := checkNamespaceVariantChildren(t.Context(), datastore.ProductVariantCursorScope{},
				func(context.Context, datastore.ProductVariantCursorScope, datastore.PageParams) (*datastore.ProductVariantMetadataPage, error) {
					return tc.raw, tc.rawErr
				},
				func(context.Context, datastore.ProductVariantCursorScope, datastore.PageParams) (*datastore.ProductVariantMetadataPage, error) {
					guarded = true
					return tc.guarded, tc.guardErr
				})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantGuarded, guarded)
		})
	}
}

func syntheticVariantPageFetch(count int, calls *int) func(int, *datastore.PageCursor, bool) (*datastore.ProductVariantMetadata, error) {
	return func(shard int, position *datastore.PageCursor, backward bool) (*datastore.ProductVariantMetadata, error) {
		*calls++
		index := count - 1
		if backward {
			index = 0
		}
		if position != nil {
			index = int(position.CreatedAt.Unix()) - 1
			if backward {
				index += 2
			}
		}
		if index < 0 || index >= count {
			return nil, nil
		}
		if backward {
			index += (shard - index%64 + 64) % 64
		} else {
			index -= (index - shard + 64) % 64
		}
		if index < 0 || index >= count {
			return nil, nil
		}
		id := uuid.UUID{}
		binary.BigEndian.PutUint64(id[8:], uint64(index+1))
		id[6], id[8] = 0x40, id[8]|0x80
		return &datastore.ProductVariantMetadata{UID: id.String(), CreationTimestamp: time.Unix(int64(index), 0)}, nil
	}
}

func TestProductVariantNativePageWorkIndependentOfFamilySize(t *testing.T) {
	for _, scope := range []datastore.ProductVariantCursorScope{
		{Namespace: "shop", NamespaceUID: uuid.NewString(), Kind: "metadata"},
		{Kind: "metadata"},
	} {
		t.Run("namespace="+scope.Namespace, func(t *testing.T) {
			var baseline float64
			for _, count := range []int{128, 1_000_000} {
				calls := 0
				output, err := collectProductVariantMetadataPage(t.Context(), scope, datastore.PageParams{First: 5}, syntheticVariantPageFetch(count, &calls))
				require.NoError(t, err)
				require.Len(t, output.Items, 5)
				require.True(t, output.HasNext)
				require.LessOrEqual(t, calls, 64+5+64)
				require.Equal(t, int64(count-1), output.Items[0].CreationTimestamp.Unix())
				allocs := testing.AllocsPerRun(10, func() {
					calls = 0
					_, err := collectProductVariantMetadataPage(t.Context(), scope, datastore.PageParams{First: 5}, syntheticVariantPageFetch(count, &calls))
					if err != nil {
						panic(err)
					}
				})
				if baseline == 0 {
					baseline = allocs
				} else {
					require.LessOrEqual(t, allocs, baseline+10, "allocation must depend on fixed shards/page, not catalog size")
				}
			}
		})
	}
}

func TestProductVariantNativePageDuplicateIdentityRequiresRepair(t *testing.T) {
	scope := datastore.ProductVariantCursorScope{Namespace: "shop", NamespaceUID: uuid.NewString(), Kind: "metadata"}
	calls := 0
	fetch := syntheticVariantPageFetch(128, &calls)
	uid := uuid.NewString()
	output, err := collectProductVariantMetadataPage(t.Context(), scope, datastore.PageParams{First: 5}, func(shard int, position *datastore.PageCursor, backward bool) (*datastore.ProductVariantMetadata, error) {
		item, err := fetch(shard, position, backward)
		if item != nil {
			item.UID = uid
		}
		return item, err
	})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, output)
}

func TestProductVariantNativePageCancellationReturnsNoPartialPage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope := datastore.ProductVariantCursorScope{Namespace: "shop", NamespaceUID: uuid.NewString(), Kind: "metadata"}
	calls := 0
	fetch := syntheticVariantPageFetch(1000, &calls)
	output, err := collectProductVariantMetadataPage(ctx, scope, datastore.PageParams{First: 5}, func(shard int, position *datastore.PageCursor, backward bool) (*datastore.ProductVariantMetadata, error) {
		item, err := fetch(shard, position, backward)
		if calls == 65 {
			cancel()
		}
		return item, err
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, output)
	require.Equal(t, 65, calls)
}

func TestProductVariantPageAuthorityConfirmsParentMembership(t *testing.T) {
	parentUID := uuid.NewString()
	created := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	scope := datastore.ProductVariantCursorScope{Namespace: "shop", NamespaceUID: uuid.NewString(), Kind: variantKindParentName, Parent: "parent"}
	metadata := &datastore.ProductVariantMetadata{
		UID: uuid.NewString(), Namespace: scope.Namespace, Name: "blue", ResourceVersion: "7", Generation: 3,
		CreationTimestamp: created, ProductRefName: "parent", ResolvedProductUID: parentUID,
	}

	variant := &datastore.ProductVariant{
		UID: metadata.UID, Namespace: metadata.Namespace, Name: metadata.Name, ResourceVersion: metadata.ResourceVersion,
		Generation: metadata.Generation, CreationTimestamp: created, ProductRefName: metadata.ProductRefName,
		OwnerReferences: []byte(`[{"kind":"Product","uid":"` + parentUID + `"}]`),
	}
	require.NoError(t, validateProductVariantPageItem(scope, metadata, variant))

	uidScope := scope
	uidScope.Kind, uidScope.Parent = variantKindProductUID, parentUID
	require.NoError(t, validateProductVariantPageItem(uidScope, metadata, variant))

	wrongNameScope := scope
	wrongNameScope.Parent = "replacement"
	require.ErrorIs(t, validateProductVariantPageItem(wrongNameScope, metadata, variant), datastore.ErrRepairRequired)

	wrongUIDScope := uidScope
	wrongUIDScope.Parent = uuid.NewString()
	require.ErrorIs(t, validateProductVariantPageItem(wrongUIDScope, metadata, variant), datastore.ErrRepairRequired)

	changed := *variant
	changed.ResourceVersion = "8"
	require.ErrorIs(t, validateProductVariantPageItem(scope, metadata, &changed), datastore.ErrProjectionNotReady)
}

func TestProductVariantPageAuthorityAcceptsNullLiveAndRejectsRetired(t *testing.T) {
	namespace := uuid.NewString()
	proof := `{"NamespaceUID":"` + namespace + `","WriteToken":"frozen"}`
	live, retired := false, true
	require.True(t, validProductVariantPageAuthority("ProductVariant", "catalog.gitstore.dev/v1beta1", nil, proof, namespace))
	require.True(t, validProductVariantPageAuthority("ProductVariant", "catalog.gitstore.dev/v1beta1", &live, proof, namespace))
	require.False(t, validProductVariantPageAuthority("ProductVariant", "catalog.gitstore.dev/v1beta1", &retired, proof, namespace))
}
