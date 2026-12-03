// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
)

func watchAdmissionJournal[T any](ctx context.Context, r *Resolver, namespace *string, resourceVersion *string, path string, convert func(datastore.ResourceWatchEvent, *model.AdmissionReport) (T, error)) (<-chan T, error) {
	ns, err := security.AuthorizeAdmissionReportCollection(ctx, r.registry, r.store, namespace, "watch")
	if err != nil {
		return nil, err
	}
	capable, ok := r.store.(datastore.AdmissionReportCapable)
	if !ok || capable.AdmissionReportStore() == nil {
		return nil, diagnosticReadUnavailable()
	}
	return watchCatalogJournal(ctx, r, "AdmissionReport", namespace, nil, resourceVersion, path, func(event datastore.ResourceWatchEvent) (T, error) {
		var zero T
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		currentNS, err := security.AuthorizeAdmissionReportCollection(check, r.registry, r.store, namespace, "watch")
		if err != nil {
			return zero, err
		}
		if ns != nil && (currentNS == nil || ns.UID != currentNS.UID) {
			return zero, diagnosticReadUnavailable()
		}
		if event.Type == datastore.ResourceWatchBookmark {
			return convert(event, nil)
		}
		var source datastore.AdmissionReport
		if len(event.Payload) == 0 || json.Unmarshal(event.Payload, &source) != nil || datastore.ValidateAdmissionReport(&source) != nil || source.Namespace != event.Namespace || source.Name != event.Name {
			return zero, diagnosticReadUnavailable()
		}
		if err = security.AuthorizeAdmissionReportDisclosure(check, r.registry, r.store, &source); err != nil {
			return zero, err
		}
		current, err := capable.AdmissionReportStore().GetAdmissionReport(check, source.UID)
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return zero, diagnosticReadUnavailable()
		}
		if event.Type == datastore.ResourceWatchDeleted || current == nil || datastore.AdmissionReportExpired(&source, time.Now()) {
			event.Type = datastore.ResourceWatchDeleted
			return convert(event, nil)
		}
		if current.IdentityDigest != source.IdentityDigest || current.Spec.RepositoryRef != source.Spec.RepositoryRef {
			return zero, diagnosticReadUnavailable()
		}
		return convert(event, admissionReportToGraphQL(&source))
	})
}

func (r *subscriptionResolver) watchAdmissionReports(ctx context.Context, namespace *string, resourceVersion *string, expression *string) (<-chan *model.AdmissionReportWatchEvent, error) {
	if expression != nil && strings.TrimSpace(*expression) != "" {
		return nil, reportQueryError("QUERY_TERM_UNSUPPORTED", "query")
	}
	return watchAdmissionJournal(ctx, r.Resolver, namespace, resourceVersion, "typed", func(event datastore.ResourceWatchEvent, value *model.AdmissionReport) (*model.AdmissionReportWatchEvent, error) {
		return &model.AdmissionReportWatchEvent{Type: model.WatchEventType(event.Type), Namespace: reportOptional(event.Namespace), Name: event.Name, ResourceVersion: watchjournal.EncodeCursor(event.Epoch, event.Sequence), Report: value}, nil
	})
}

func (r *subscriptionResolver) watchAdmissionResources(ctx context.Context, namespace *string, selector *model.LabelSelectorInput, resourceVersion *string) (<-chan *model.WatchEvent, error) {
	if selector != nil {
		return nil, reportQueryError("QUERY_TERM_UNSUPPORTED", "selector")
	}
	return watchAdmissionJournal(ctx, r.Resolver, namespace, resourceVersion, "generic", func(event datastore.ResourceWatchEvent, value *model.AdmissionReport) (*model.WatchEvent, error) {
		out := &model.WatchEvent{Type: model.WatchEventType(event.Type), Kind: "AdmissionReport", Namespace: reportOptional(event.Namespace), Name: event.Name, ResourceVersion: watchjournal.EncodeCursor(event.Epoch, event.Sequence)}
		if value != nil {
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			if err = json.Unmarshal(raw, &out.Object); err != nil {
				return nil, err
			}
		}
		return out, nil
	})
}
