// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	namespacecontroller "github.com/gitstore-dev/gitstore/controller-manager/internal/namespace"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
)

const namespaceFields = `
  metadata { uid name resourceVersion generation revision finalizers deletionTimestamp owner { kind name } }
  spec { tier }
  status {
    observedGeneration
    lastAppliedRevision
    conditions { type status observedGeneration lastTransitionTime reason message }
  }
`

const namespacesControllerListQuery = `
query($after: String) {
  namespaces(first: 100, after: $after) {
    edges {
      node {
` + namespaceFields + `
      }
    }
    pageInfo { hasNextPage endCursor }
  }
}`

const watchNamespacesSubscription = `
subscription($resourceVersion: String) {
  watchNamespaces(resourceVersion: $resourceVersion) {
    type
    name
    resourceVersion
    namespace {
` + namespaceFields + `
    }
  }
}`

type namespaceMetadataJSON struct {
	DeletionTimestamp *time.Time                  `json:"deletionTimestamp"`
	Owner             struct{ Kind, Name string } `json:"owner"`
	UID               string                      `json:"uid"`
	Name              string                      `json:"name"`
	ResourceVersion   string                      `json:"resourceVersion"`
	Revision          string                      `json:"revision"`
	Generation        int64                       `json:"generation"`
	Finalizers        []string                    `json:"finalizers"`
}

type namespaceStatusJSON struct {
	ObservedGeneration  int64           `json:"observedGeneration"`
	LastAppliedRevision string          `json:"lastAppliedRevision"`
	Conditions          []conditionJSON `json:"conditions"`
}

type namespaceNodeJSON struct {
	Spec     struct{ Tier string } `json:"spec"`
	Metadata namespaceMetadataJSON `json:"metadata"`
	Status   *namespaceStatusJSON  `json:"status"`
}

func (n namespaceNodeJSON) toNamespace() namespacecontroller.Namespace {
	out := namespacecontroller.Namespace{
		Tier:              n.Spec.Tier,
		OwnerKind:         n.Metadata.Owner.Kind,
		OwnerSubject:      n.Metadata.Owner.Name,
		DeletionTimestamp: n.Metadata.DeletionTimestamp,
		UID:               n.Metadata.UID,
		Name:              n.Metadata.Name,
		Generation:        n.Metadata.Generation,
		ResourceVersion:   n.Metadata.ResourceVersion,
		Revision:          n.Metadata.Revision,
		Finalizers:        n.Metadata.Finalizers,
	}
	if n.Status == nil {
		return out
	}
	out.Status = status.ResourceStatus{
		ResourceVersion:     n.Metadata.ResourceVersion,
		ObservedGeneration:  n.Status.ObservedGeneration,
		LastAppliedRevision: n.Status.LastAppliedRevision,
	}
	for _, condition := range n.Status.Conditions {
		out.Status.Conditions = append(out.Status.Conditions, &status.Condition{
			Type:               condition.Type,
			Status:             condition.Status,
			ObservedGeneration: condition.ObservedGeneration,
			LastTransitionTime: condition.LastTransitionTime,
			Reason:             condition.Reason,
			Message:            condition.Message,
		})
	}
	return out
}

type namespacesControllerListResponse struct {
	Namespaces struct {
		Edges []struct {
			Node namespaceNodeJSON `json:"node"`
		} `json:"edges"`
		PageInfo struct {
			HasNextPage bool    `json:"hasNextPage"`
			EndCursor   *string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"namespaces"`
}

// NamespaceListWatcher lists Namespaces and watches the typed Namespace
// resource stream.
type NamespaceListWatcher struct {
	client *graphqlclient.Client
}

// NewNamespaceListWatcher returns a Namespace ListWatcher.
func NewNamespaceListWatcher(client *graphqlclient.Client) *NamespaceListWatcher {
	return &NamespaceListWatcher{client: client}
}

const namespaceWatchBootstrapCursor = "__namespace_watch_bootstrap__"

// List establishes a typed durable cursor before paginating Namespaces. Changes
// racing with the snapshot are replayed by the subsequent Watch from that
// cursor.
func (lw *NamespaceListWatcher) List(ctx context.Context) (ListResponse[namespacecontroller.Namespace], error) {
	return collectList[namespacecontroller.Namespace](ctx, lw)
}

func (lw *NamespaceListWatcher) ListPages(ctx context.Context, visit func([]namespacecontroller.Namespace) error) (string, error) {
	if visit == nil {
		return "", errors.New("listwatch: missing namespace page visitor")
	}
	cursor, err := bootstrapCursor[namespacecontroller.Namespace](ctx, lw, namespaceWatchBootstrapCursor)
	if err != nil {
		return "", err
	}
	var after *string
	for {
		var response namespacesControllerListResponse
		vars := map[string]any{}
		if after != nil {
			vars["after"] = *after
		}
		if err := lw.client.Query(ctx, namespacesControllerListQuery, vars, &response); err != nil {
			return "", fmt.Errorf("listwatch: list namespaces: %w", err)
		}
		observeListPage(ctx, len(response.Namespaces.Edges))
		items := make([]namespacecontroller.Namespace, 0, len(response.Namespaces.Edges))
		for _, edge := range response.Namespaces.Edges {
			item := edge.Node.toNamespace()
			items = append(items, item)
		}
		if err := visit(items); err != nil {
			return "", err
		}
		after, err = nextListCursor(response.Namespaces.PageInfo.HasNextPage, response.Namespaces.PageInfo.EndCursor, after)
		if err != nil {
			return "", err
		}
		if after == nil {
			break
		}
	}
	return cursor, nil
}

// Watch opens the typed watchNamespaces stream for Namespace events.
func (lw *NamespaceListWatcher) Watch(ctx context.Context, resourceVersion string) (Watcher[namespacecontroller.Namespace], error) {
	vars := map[string]any{}
	if resourceVersion != "" {
		vars["resourceVersion"] = resourceVersion
	}
	subscription, err := lw.client.SubscribeResourceWatch(ctx, watchNamespacesSubscription, vars)
	if err != nil {
		if isWatchExpiredErr(err) {
			return nil, fmt.Errorf("listwatch: watch namespaces: %w", ErrWatchExpired)
		}
		return nil, fmt.Errorf("listwatch: watch namespaces: %w", err)
	}

	watcher := &namespaceWatcher{
		watchStop:    newWatchStop(subscription.Stop),
		subscription: subscription,
		events:       make(chan WatchEvent[namespacecontroller.Namespace], 16),
	}
	go watcher.run()
	return watcher, nil
}

type namespaceWatchEventJSON struct {
	Type            string             `json:"type"`
	Name            string             `json:"name"`
	ResourceVersion string             `json:"resourceVersion"`
	Namespace       *namespaceNodeJSON `json:"namespace"`
}

type namespaceWatcher struct {
	*watchStop
	subscription graphqlclient.Subscription
	events       chan WatchEvent[namespacecontroller.Namespace]
	err          error
}

func (w *namespaceWatcher) Events() <-chan WatchEvent[namespacecontroller.Namespace] {
	return w.events
}

func (w *namespaceWatcher) Err() error { return w.err }

func (w *namespaceWatcher) run() {
	defer close(w.events)
	for raw := range w.subscription.Next() {
		var payload struct {
			WatchResources namespaceWatchEventJSON `json:"watchNamespaces"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			w.err = fmt.Errorf("listwatch: decode typed Namespace watch payload: %w", err)
			return
		}
		event := payload.WatchResources
		var eventType EventType
		switch event.Type {
		case "ADDED":
			eventType = Added
		case "MODIFIED":
			eventType = Modified
		case "DELETED":
			eventType = Deleted
		case "BOOKMARK":
			eventType = Bookmark
		case "REPLAY_COMPLETE":
			eventType = ReplayComplete
		default:
			w.err = fmt.Errorf("listwatch: unknown Namespace event type %q", event.Type)
			return
		}

		item := namespacecontroller.Namespace{Name: event.Name, ResourceVersion: event.ResourceVersion}
		if event.Namespace != nil {
			item = event.Namespace.toNamespace()
		}
		if !sendWatchEvent(w.watchStop, w.events, WatchEvent[namespacecontroller.Namespace]{
			Type:            eventType,
			Object:          item,
			ResourceVersion: event.ResourceVersion,
		}) {
			return
		}
	}
	if err := w.subscription.Err(); err != nil {
		if isWatchExpiredErr(err) {
			w.err = ErrWatchExpired
		} else {
			w.err = err
		}
	}
}
