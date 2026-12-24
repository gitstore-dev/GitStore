// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"github.com/gitstore-dev/gitstore/controller-manager/internal/collection"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
)

const collectionsListQuery = `
query($namespace: String!, $after: String) {
  resources: collections(namespace: $namespace, first: 100, after: $after) {
    edges { node {
` + collection.GraphQLFields + `
    } }
    pageInfo { hasNextPage endCursor }
  }
}`

const watchCollectionsSubscription = `
subscription($resourceVersion: String) {
  event: watchCollections(resourceVersion: $resourceVersion) {
    type namespace name resourceVersion
    resource: collection {
` + collection.GraphQLFields + `
    }
  }
}`

// CollectionListWatcher observes Collections with their selector and status for
// the membership controller. It is separate from the metadata-only Collection
// translation-target observer.
type CollectionListWatcher struct {
	*resourceListWatcher[collection.Resource]
}

func NewCollectionListWatcher(client *graphqlclient.Client) *CollectionListWatcher {
	return &CollectionListWatcher{&resourceListWatcher[collection.Resource]{
		client: client, kind: collection.APIKind,
		listQuery: collectionsListQuery, watchQuery: watchCollectionsSubscription,
		identity: func(resource collection.Resource) (string, string, error) {
			return resource.Metadata.Namespace, resource.Metadata.Name, resource.Validate()
		},
		tombstone: func(namespace, name string) collection.Resource {
			return collection.Resource{Kind: collection.APIKind, Metadata: collection.Metadata{Namespace: namespace, Name: name}}
		},
	}}
}

var _ PagedListWatcher[collection.Resource] = (*CollectionListWatcher)(nil)
