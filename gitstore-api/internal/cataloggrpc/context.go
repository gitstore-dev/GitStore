// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

	catalogv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/catalog/v1"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	admissioncatalog "github.com/gitstore-dev/gitstore/api/internal/admission/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func validationRefs(trees []*catalogv1.ResourceValidationTree) []*catalogv1.ReceiveRef {
	refs := make([]*catalogv1.ReceiveRef, 0, len(trees))
	for _, tree := range trees {
		refs = append(refs, tree.GetRef())
	}
	return refs
}

func (s *Server) validateAuthorizedTrees(ctx context.Context, repositoryID string, trees []*catalogv1.ResourceValidationTree) ([]*catalogv1.ValidationError, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	namespace, err := s.resolveNamespaceIdentifier(ctx, repositoryID)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "repository authorization facts unavailable")
	}
	type candidateTree struct {
		entries    []*parsedEntry
		operations map[string]resourceAdmissionOperation
	}
	var candidates []candidateTree
	for _, tree := range trees {
		oldEntries, err := s.parseDeletionTreeEntries(ctx, tree.GetOldBlobs(), namespace)
		if err != nil {
			if ctx.Err() != nil {
				return nil, status.FromContextError(ctx.Err()).Err()
			}
			return nil, status.Error(codes.InvalidArgument, "invalid old resource tree")
		}
		newEntries, err := s.parseDeletionTreeEntries(ctx, tree.GetProposedBlobs(), namespace)
		if err != nil {
			if ctx.Err() != nil {
				return nil, status.FromContextError(ctx.Err()).Err()
			}
			return nil, status.Error(codes.InvalidArgument, "invalid proposed resource tree")
		}
		changes := deriveResourceAdmissionOperations(oldEntries, newEntries, nil)
		if err := s.authorizeOperations(ctx, changes); err != nil {
			return nil, err
		}
		hasTargetCheck := false
		for _, change := range changes {
			hasTargetCheck = hasTargetCheck || (change.newEntry != nil &&
				(change.newEntry.parsed.Translation != nil || change.newEntry.parsed.ProductVariant != nil))
		}
		if !hasTargetCheck {
			continue
		}
		operations := make(map[string]resourceAdmissionOperation, len(newEntries)+len(changes))
		for _, entry := range newEntries {
			operations[entry.identity.key()] = resourceAdmissionOperation{
				operation: admission.Operation("READ"), identity: entry.identity, newEntry: entry,
			}
		}
		for _, change := range changes {
			operations[change.identity.key()] = change
		}
		candidates = append(candidates, candidateTree{entries: newEntries, operations: operations})
	}
	var findings []*catalogv1.ValidationError
	for _, candidate := range candidates {
		variantChecks := 0
		var changedVariants []*parsedEntry
		parents := make(map[string]*variantManifestParent)
		for _, entry := range candidate.entries {
			if err := ctx.Err(); err != nil {
				return nil, status.FromContextError(err).Err()
			}
			if candidate.operations[entry.identity.key()].operation == admission.Operation("READ") {
				continue
			}
			if entry.parsed.ProductVariant != nil {
				variantChecks++
				if variantChecks > validate.PricingCandidateVariantLimit {
					return []*catalogv1.ValidationError{pricingFieldValidationError(&validate.PricingFieldError{
						Field: "variants", Reason: "candidate contains more than 64 changed variants",
					}, nil)}, nil
				}
				issues, err := s.validateVariantManifestOptions(ctx, entry, namespace, candidate.operations, parents)
				if err != nil {
					return nil, err
				}
				findings = append(findings, issues...)
				changedVariants = append(changedVariants, entry)
				continue
			}
			if entry.parsed.Translation == nil {
				continue
			}
			_, err := validate.ValidateTranslationSnapshot(ctx, entry.parsed.Translation, entry.body, namespace, nil)
			if err == nil {
				_, err = s.validateTranslationManifestTarget(ctx, entry.parsed, entry.body, namespace, candidate.operations)
			}
			if ctx.Err() != nil {
				return nil, status.FromContextError(ctx.Err()).Err()
			}
			if err != nil {
				issues, typed := validate.TranslationValidationErrors(entry.path, err)
				if !typed {
					return nil, err
				}
				findings = append(findings, issues...)
			}
		}
		if len(findings) == 0 {
			issues, err := validateVariantCandidateClaimCollisions(ctx, changedVariants, candidate.entries, parents)
			if err != nil {
				return nil, err
			}
			if len(issues) == 0 {
				issues, err = s.validateVariantStoredSKUClaims(ctx, namespace, changedVariants)
				if err != nil {
					return nil, err
				}
			}
			findings = append(findings, issues...)
		}
	}
	return findings, nil
}

func (s *Server) validateVariantManifestOptions(ctx context.Context, entry *parsedEntry, namespace string, operations map[string]resourceAdmissionOperation, parents map[string]*variantManifestParent) ([]*catalogv1.ValidationError, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	reference := entry.parsed.ProductVariant.Spec.ProductRef
	if reference == nil || reference.Name == "" {
		return nil, nil
	}
	parent, cached := parents[reference.Name]
	if !cached {
		var findings []*catalogv1.ValidationError
		var err error
		parent, findings, err = s.lookupVariantManifestParentOptions(ctx, entry, namespace, operations)
		if err != nil || len(findings) != 0 {
			return findings, err
		}
		parents[reference.Name] = parent
	}
	return variantManifestOptionFindings(entry, parent), nil
}

type variantManifestParent struct {
	options []catalog.ProductOptionKeySet
}

func (s *Server) lookupVariantManifestParentOptions(ctx context.Context, entry *parsedEntry, namespace string, operations map[string]resourceAdmissionOperation) (*variantManifestParent, []*catalogv1.ValidationError, error) {
	source := entry.parsed.ProductVariant
	if source.Spec.ProductRef == nil || source.Spec.ProductRef.Name == "" {
		return nil, nil, nil
	}
	identity := resourceIdentity{
		APIVersion: source.APIVersion, Kind: "Product", Namespace: namespace, Name: source.Spec.ProductRef.Name,
	}
	if err := s.authorizeOperation(ctx, identity, admission.Operation("READ"), nil, nil); err != nil {
		return nil, nil, err
	}
	var spec []byte
	if operation, supplied := operations[identity.key()]; supplied {
		if operation.operation == admission.OperationDelete {
			return nil, variantTerminatingParentFinding(entry.path), nil
		}
		if operation.newEntry == nil || operation.newEntry.parsed.Product == nil {
			return nil, nil, status.Error(codes.Unavailable, "proposed parent options unavailable")
		}
		var err error
		spec, err = json.Marshal(operation.newEntry.parsed.Product.Spec)
		if err != nil {
			return nil, nil, status.Error(codes.Unavailable, "proposed parent options unavailable")
		}
	} else {
		parent, err := s.store.GetProductByName(ctx, namespace, identity.Name)
		if ctx.Err() != nil {
			return nil, nil, status.FromContextError(ctx.Err()).Err()
		}
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, admissionOperationalError(err)
		}
		if parent == nil || parent.Namespace != namespace || parent.Name != identity.Name {
			return nil, nil, status.Error(codes.Unavailable, "parent options unavailable")
		}
		if parent.DeletionTimestamp != nil {
			return nil, variantTerminatingParentFinding(entry.path), nil
		}
		spec = parent.Spec
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, status.FromContextError(err).Err()
	}
	options, err := catalog.DecodeProductOptionKeySets(spec)
	if err != nil {
		return nil, nil, status.Error(codes.Unavailable, "parent options unavailable")
	}
	return &variantManifestParent{options: options}, nil, nil
}

func variantManifestOptionFindings(entry *parsedEntry, parent *variantManifestParent) []*catalogv1.ValidationError {
	if parent == nil {
		return nil
	}
	if accepted, reason := admissioncatalog.ValidateSelectedOptionKeys(entry.parsed.ProductVariant.Spec.SelectedOptions, parent.options); !accepted {
		return []*catalogv1.ValidationError{{
			FilePath: entry.path, Field: "spec.selectedOptions", Constraint: "IncompatibleOptions", Message: reason,
		}}
	}
	return nil
}

func validateVariantCandidateClaimCollisions(ctx context.Context, changed, proposed []*parsedEntry, parents map[string]*variantManifestParent) ([]*catalogv1.ValidationError, error) {
	if len(changed) == 0 {
		return nil, nil
	}
	type combinationKey struct{ parent, canonical string }
	// Only bounded changed submissions add keys; retained siblings do not grow these maps.
	skus := make(map[string]*parsedEntry, len(changed))
	combinations := make(map[combinationKey]*parsedEntry, len(changed))
	submissions := make(map[*parsedEntry]bool, len(changed))
	combination := func(entry *parsedEntry) (combinationKey, bool) {
		source := entry.parsed.ProductVariant
		if source.Spec.ProductRef == nil {
			return combinationKey{}, false
		}
		parentName := source.Spec.ProductRef.Name
		parent := parents[parentName]
		if parent == nil || len(parent.options) == 0 || len(source.Spec.SelectedOptions) != len(parent.options) {
			return combinationKey{}, false
		}
		pairs := make([]catalog.ProductOptionKeyPair, len(source.Spec.SelectedOptions))
		for i, pair := range source.Spec.SelectedOptions {
			pairs[i] = catalog.ProductOptionKeyPair(pair)
		}
		canonical, err := catalog.EncodeProductVariantOptions(pairs)
		if err != nil {
			return combinationKey{}, false
		}
		return combinationKey{parent: parentName, canonical: string(canonical.Bytes)}, true
	}
	for _, entry := range changed {
		submissions[entry] = true
		if sku := entry.parsed.ProductVariant.Spec.SKU; sku != "" && skus[sku] == nil {
			skus[sku] = entry
		}
		if key, complete := combination(entry); complete && combinations[key] == nil {
			combinations[key] = entry
		}
	}
	for _, entry := range proposed {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		if entry.parsed.ProductVariant == nil {
			continue
		}
		conflict := func(other *parsedEntry, field, reason string) []*catalogv1.ValidationError {
			if other == nil || other == entry {
				return nil
			}
			submission := entry
			if !submissions[entry] {
				submission = other
			}
			return []*catalogv1.ValidationError{{
				FilePath: submission.path, Field: field, Constraint: reason,
				Message: field + ": candidate contains conflicting ProductVariant claims",
			}}
		}
		if issues := conflict(skus[entry.parsed.ProductVariant.Spec.SKU], "spec.sku", "DuplicateSKU"); len(issues) != 0 {
			return issues, nil
		}
		if key, complete := combination(entry); complete {
			if issues := conflict(combinations[key], "spec.selectedOptions", "DuplicateCombination"); len(issues) != 0 {
				return issues, nil
			}
		}
	}
	return nil, nil
}

func variantTerminatingParentFinding(path string) []*catalogv1.ValidationError {
	return []*catalogv1.ValidationError{{
		FilePath: path, Field: "spec.productRef", Constraint: "ProductTerminating",
		Message: "new submissions cannot target a terminating Product, including one deleted by the candidate",
	}}
}

func (s *Server) validateVariantStoredSKUClaims(ctx context.Context, namespace string, changed []*parsedEntry) ([]*catalogv1.ValidationError, error) {
	unavailable := func() ([]*catalogv1.ValidationError, error) {
		return nil, status.Error(codes.Unavailable, "SKU claim evidence unavailable")
	}
	for _, entry := range changed {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		sku := entry.parsed.ProductVariant.Spec.SKU
		if sku == "" {
			continue
		}
		owner, err := s.store.GetProductVariantBySKU(ctx, namespace, sku)
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		if errors.Is(err, datastore.ErrNotFound) && owner == nil {
			continue
		}
		if err != nil {
			return nil, admissionOperationalError(err)
		}
		if owner == nil || owner.UID == "" || owner.Name == "" || owner.Namespace != namespace || owner.SKU != sku {
			return unavailable()
		}
		if owner.Name != entry.identity.Name {
			return []*catalogv1.ValidationError{{
				FilePath: entry.path, Field: "spec.sku", Constraint: "DuplicateSKU",
				Message: "spec.sku: SKU is assigned to another ProductVariant",
			}}, nil
		}
		current, err := s.store.GetProductVariantByName(ctx, namespace, entry.identity.Name)
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		if err != nil {
			return nil, admissionOperationalError(err)
		}
		if current == nil || current.UID != owner.UID || current.Namespace != namespace || current.Name != owner.Name || current.SKU != sku {
			return unavailable()
		}
	}
	return nil, nil
}

// The service credential authenticates transport, not a cached grant. Every
// callback binds sanitized identity facts to this exact receive and ref set.
func (s *Server) authenticateCallback(ctx context.Context, method string, request proto.Message, repositoryID string, envelope *catalogv1.CallbackAuthorization, refs []*catalogv1.ReceiveRef) (context.Context, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get(auth.RPCSignatureMetadata)
	if len(values) != 1 || len(md.Get("authorization")) != 0 {
		return ctx, status.Error(codes.Unauthenticated, "authenticated Git service required")
	}
	digest, expires, err := auth.VerifyRPC(s.serviceSecret, "gitstore-api", method, values[0], request, time.Now())
	if err != nil && s.serviceSecretPrevious != "" {
		digest, expires, err = auth.VerifyRPC(s.serviceSecretPrevious, "gitstore-api", method, values[0], request, time.Now())
	}
	if err != nil {
		return ctx, status.Error(codes.Unauthenticated, "invalid signed callback")
	}
	consumed, err := s.store.TryConsumeServiceAccountAssertion(ctx, digest, expires)
	if err != nil {
		return ctx, status.Error(codes.Unavailable, "callback replay check unavailable")
	}
	if !consumed {
		return ctx, status.Error(codes.Unauthenticated, "callback replay rejected")
	}
	if len(refs) == 0 {
		return ctx, status.Error(codes.InvalidArgument, "callback refs are required")
	}
	if envelope == nil || repositoryID == "" || envelope.GetRepositoryId() != repositoryID || envelope.GetReceiveId() == "" || len(envelope.GetReceiveId()) > 128 || strings.IndexFunc(envelope.GetReceiveId(), unicode.IsControl) >= 0 || len(refs) == 0 || len(refs) > 256 || len(refs) != len(envelope.GetRefs()) {
		return ctx, status.Error(codes.PermissionDenied, "callback receive binding is invalid")
	}
	seen := map[string]bool{}
	// Git has already validated object IDs before constructing the callback.
	// Here equality to the authenticated receive snapshot, plus bounded input,
	// is the authority check; this layer does not resolve arbitrary refs.
	oid := func(value string) bool {
		return value != "" && len(value) <= 128 && strings.IndexFunc(value, unicode.IsControl) < 0
	}
	for i, ref := range refs {
		if ref == nil || !proto.Equal(ref, envelope.Refs[i]) || !strings.HasPrefix(ref.GetRefName(), "refs/") || len(ref.GetRefName()) > 1024 || strings.IndexFunc(ref.GetRefName(), unicode.IsControl) >= 0 || !oid(ref.GetOldCommitSha()) || !oid(ref.GetNewCommitSha()) || seen[ref.GetRefName()] {
			return ctx, status.Error(codes.PermissionDenied, "callback ref binding is invalid")
		}
		seen[ref.GetRefName()] = true
	}
	actor := envelope.GetActor()
	principal := &auth.Principal{Subject: actor.GetSubject(), Issuer: actor.GetIssuer(), Groups: append([]string(nil), actor.GetGroups()...), AuthMethod: actor.GetAuthMethod(), ServiceAccountUID: actor.GetServiceAccountUid()}
	if !auth.ValidTrustedPrincipal(principal) || principal.AuthMethod == "none" || principal.AuthMethod == "serviceaccount-assertion" {
		return ctx, status.Error(codes.Unauthenticated, "verified callback actor required")
	}
	// Committed RBAC is repaired from Git without reauthorizing the historical
	// actor. Ordinary catalog admission retains its live identity check below.
	if method != catalogv1.CatalogService_AdmitResources_FullMethodName {
		principal, err = s.authenticateLiveCallbackActor(ctx, principal)
		if err != nil {
			return ctx, err
		}
	}
	return auth.ContextWithPrincipal(ctx, principal), nil
}

func (s *Server) authenticateLiveCallbackActor(ctx context.Context, principal *auth.Principal) (*auth.Principal, error) {
	if principal.ServiceAccountUID != "" {
		name := strings.TrimPrefix(principal.Subject, "system:serviceaccount:")
		account, err := s.store.GetServiceAccountBySubject(ctx, name)
		if err != nil || account == nil || account.Disabled || account.DeletionTimestamp != nil || account.UID != principal.ServiceAccountUID {
			return nil, status.Error(codes.Unauthenticated, "callback ServiceAccount is no longer valid")
		}
	}
	if s.registry == nil || s.registry.AuthZ() == nil {
		return nil, status.Error(codes.Unavailable, "callback authorizer unavailable")
	}
	enriched, err := auth.EnrichPrincipal(ctx, s.registry.UserDir(), principal)
	if errors.Is(err, auth.ErrProfileInactive) {
		return nil, status.Error(codes.Unauthenticated, "callback actor is no longer active")
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, "callback directory facts unavailable")
	}
	return enriched, nil
}

// AdmissionContext carries per-request state for the post-receive admission
// phase. It is populated once per AdmitResources call from a single DB lookup
// (repository → namespace) and threaded through all per-resource admit helpers.
type AdmissionContext struct {
	RepositoryID string
	Namespace    string    // resolved namespace identifier
	ActorSubject string    // authenticated principal that performed the push
	CommitSHA    string    // full SHA of the accepted push commit
	RefName      string    // fully-qualified ref, e.g. "refs/heads/main"
	Revision     string    // human revision label, e.g. "main@sha1:abc123"
	Now          time.Time // admission timestamp, set once for the entire push
	// tipCommitSHA fences writes while CommitSHA retains the accepted source revision.
	tipCommitSHA string
	entry        *parsedEntry
	createOnly   bool
	superseded   *bool
	pricingCheck *validate.PricingCheck
}

func (c AdmissionContext) markSuperseded() {
	if c.superseded != nil {
		*c.superseded = true
	}
}

func (c AdmissionContext) wasSuperseded() bool {
	return c.superseded != nil && *c.superseded
}

func (c AdmissionContext) guardCommitSHA() string {
	if c.tipCommitSHA != "" {
		return c.tipCommitSHA
	}
	return c.CommitSHA
}

func (c AdmissionContext) forEntry(entry *parsedEntry) AdmissionContext {
	c.entry = entry
	// Namespace's existing convergence contract records the live authoring tip.
	// Other resources retain the commit that supplied their accepted content.
	if entry != nil && entry.parsed != nil && entry.parsed.Namespace != nil && c.tipCommitSHA != "" {
		c.CommitSHA = c.tipCommitSHA
		c.Revision = strings.TrimPrefix(c.RefName, "refs/heads/") + "@sha1:" + c.tipCommitSHA
	}
	return c
}
