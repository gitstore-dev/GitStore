// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"encoding/binary"
	"fmt"
	"maps"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/hashicorp/go-memdb"
)

// repositoryNamespaceOrderIndex supports bounded first-page lifecycle probes
// without materializing and sorting all repositories in the namespace.
type repositoryNamespaceOrderIndex struct{}

type productNamespaceOrderIndex struct{}

type productNamespaceUIDOrderIndex struct{}

func (productNamespaceUIDOrderIndex) FromObject(raw interface{}) (bool, []byte, error) {
	product := raw.(*datastore.Product)
	return true, namespaceUIDOrderKey(product.Namespace, product.NamespaceUID, product.CreationTimestamp, product.UID), nil
}

func (productNamespaceUIDOrderIndex) FromArgs(args ...interface{}) ([]byte, error) {
	if len(args) == 1 {
		key, ok := args[0].(string)
		if !ok {
			return nil, datastore.ErrInvalidArgument
		}
		return []byte(key), nil
	}
	if len(args) != 2 {
		return nil, datastore.ErrInvalidArgument
	}
	namespace, namespaceOK := args[0].(string)
	namespaceUID, namespaceUIDOK := args[1].(string)
	if !namespaceOK || !namespaceUIDOK {
		return nil, datastore.ErrInvalidArgument
	}
	return namespaceUIDOrderPrefix(namespace, namespaceUID), nil
}

func (productNamespaceOrderIndex) FromObject(raw interface{}) (bool, []byte, error) {
	product := raw.(*datastore.Product)
	return true, namespaceOrderKey(product.Namespace, product.CreationTimestamp, product.UID), nil
}

func (productNamespaceOrderIndex) FromArgs(args ...interface{}) ([]byte, error) {
	if len(args) != 1 {
		return nil, datastore.ErrInvalidArgument
	}
	key, ok := args[0].(string)
	if !ok {
		return nil, datastore.ErrInvalidArgument
	}
	return []byte(key), nil
}

func (repositoryNamespaceOrderIndex) FromObject(raw interface{}) (bool, []byte, error) {
	repository := raw.(*datastore.Repository)
	return true, namespaceOrderKey(repository.Namespace, repository.CreationTimestamp, repository.UID), nil
}

func namespaceOrderKey(namespace string, createdAt time.Time, uid string) []byte {
	key := namespaceOrderPrefix(namespace)
	return append(key, productOrderPosition(createdAt, uid)...)
}

func namespaceUIDOrderKey(namespace, namespaceUID string, createdAt time.Time, uid string) []byte {
	key := namespaceUIDOrderPrefix(namespace, namespaceUID)
	return append(key, productOrderPosition(createdAt, uid)...)
}

func namespaceOrderPrefix(namespace string) []byte {
	return append([]byte(namespace), 0)
}

func namespaceUIDOrderPrefix(namespace, namespaceUID string) []byte {
	key := namespaceOrderPrefix(namespace)
	key = binary.BigEndian.AppendUint64(key, uint64(len(namespaceUID)))
	return append(key, namespaceUID...)
}

func productOrderPosition(createdAt time.Time, uid string) []byte {
	key := make([]byte, 0, 12+len(uid))
	key = binary.BigEndian.AppendUint64(key, ^(uint64(createdAt.Unix()) ^ (1 << 63)))
	key = binary.BigEndian.AppendUint32(key, ^uint32(createdAt.Nanosecond()))
	for _, value := range []byte(uid) {
		key = append(key, ^value)
	}
	return key
}

func (repositoryNamespaceOrderIndex) FromArgs(args ...interface{}) ([]byte, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("repository namespace index requires one namespace")
	}
	namespace, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("repository namespace index requires a string")
	}
	return append([]byte(namespace), 0), nil
}

func (index repositoryNamespaceOrderIndex) PrefixFromArgs(args ...interface{}) ([]byte, error) {
	return index.FromArgs(args...)
}

var schema = &memdb.DBSchema{
	Tables: map[string]*memdb.TableSchema{
		"admission_discovery":   {Name: "admission_discovery", Indexes: map[string]*memdb.IndexSchema{"id": {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "ID"}}}},
		"admission_diagnostics": {Name: "admission_diagnostics", Indexes: map[string]*memdb.IndexSchema{"id": {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "UID"}}}},
		"admission_reports": {
			Name:    "admission_reports",
			Indexes: map[string]*memdb.IndexSchema{"id": {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "UID"}}},
		},
		"rbac_namespace_cleanup": {
			Name: "rbac_namespace_cleanup",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "ID"}},
			},
		},
		"rbac_resource": {
			Name: "rbac_resource",
			Indexes: map[string]*memdb.IndexSchema{
				"id":       {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "ID"}},
				"uid":      {Name: "uid", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "UID"}},
				"tier":     {Name: "tier", Indexer: &memdb.StringFieldIndex{Field: "TierID"}},
				"role_uid": optionalStringIndex("role_uid", "RoleUID"),
			},
		},
		"rbac_tier": {
			Name: "rbac_tier",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "TierID"}},
			},
		},
		"rbac_guard": {
			Name: "rbac_guard",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "RoleUID"}},
			},
		},
		"rbac_claim": {
			Name: "rbac_claim",
			Indexes: map[string]*memdb.IndexSchema{
				"id":       {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "ID"}},
				"role_uid": {Name: "role_uid", Indexer: &memdb.StringFieldIndex{Field: "RoleUID"}},
			},
		},
		"product": resourceTableSchema("product", map[string]*memdb.IndexSchema{
			"repository_id":       optionalStringIndex("repository_id", "RepositoryID"),
			"namespace_order":     {Name: "namespace_order", Unique: true, Indexer: productNamespaceOrderIndex{}},
			"namespace_uid_order": {Name: "namespace_uid_order", Unique: true, Indexer: productNamespaceUIDOrderIndex{}},
		}),
		"product_variant_relation_head": {
			Name: "product_variant_relation_head",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
					&memdb.UUIDFieldIndex{Field: "NamespaceUID"},
					&memdb.UUIDFieldIndex{Field: "ProductUID"},
				}}},
				"product_uid": {Name: "product_uid", Unique: true, Indexer: &memdb.UUIDFieldIndex{Field: "ProductUID"}},
			},
		},
		"product_variant_combination": {
			Name: "product_variant_combination",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
					&memdb.UUIDFieldIndex{Field: "NamespaceUID"},
					&memdb.UUIDFieldIndex{Field: "ProductUID"},
					&memdb.StringFieldIndex{Field: "Hash"},
				}}},
			},
		},
		"product_variant_assignment": {
			Name: "product_variant_assignment",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.UUIDFieldIndex{Field: "VariantUID"}},
			},
		},
		"translation": resourceTableSchema("translation", map[string]*memdb.IndexSchema{
			"repository_id": optionalStringIndex("repository_id", "RepositoryID"),
		}),
		"translation_binding": {
			Name: "translation_binding",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.UUIDFieldIndex{Field: "TranslationUID"}},
			},
		},
		"translation_target_fence": {
			Name: "translation_target_fence",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "ID"}},
			},
		},
		"translation_target_clock": {
			Name: "translation_target_clock",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "Namespace"}},
			},
		},
		"translation_target_audit": {
			Name: "translation_target_audit",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.UUIDFieldIndex{Field: "NamespaceUID"}},
			},
		},
		"translation_index_head":        translationAllocationTable("translation_index_head"),
		"translation_index_reservation": translationAllocationTable("translation_index_reservation"),
		"translation_index_cell":        translationCellTable(),
		"translation_source_placements": translationAllocationTable("translation_source_placements"),
		"deleted_translation_uid": {
			Name: "deleted_translation_uid",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.UUIDFieldIndex{Field: "UID"}},
			},
		},
		"deleted_target_uid": {
			Name: "deleted_target_uid",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "ID"}},
			},
		},
		"file": resourceTableSchema("file", map[string]*memdb.IndexSchema{
			"repository_id": optionalStringIndex("repository_id", "RepositoryID"),
		}),
		"category_taxonomy": resourceTableSchema("category_taxonomy", map[string]*memdb.IndexSchema{
			"parent_name":   optionalStringIndex("parent_name", "ParentName"),
			"ancestor_path": optionalStringIndex("ancestor_path", "AncestorPath"),
			"repository_id": optionalStringIndex("repository_id", "RepositoryID"),
		}),
		"category_ancestor_index": {
			Name: "category_ancestor_index",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {
					Name:    "id",
					Unique:  true,
					Indexer: &memdb.StringFieldIndex{Field: "ID"},
				},
				"ancestor": {
					Name:   "ancestor",
					Unique: false,
					Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
						&memdb.StringFieldIndex{Field: "Namespace"},
						&memdb.StringFieldIndex{Field: "Ancestor"},
					}},
				},
				"descendant": {
					Name:   "descendant",
					Unique: false,
					Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
						&memdb.StringFieldIndex{Field: "Namespace"},
						&memdb.StringFieldIndex{Field: "Descendant"},
					}},
				},
			},
		},
		"service_account": {
			Name: "service_account",
			Indexes: map[string]*memdb.IndexSchema{
				"id":   {Name: "id", Unique: true, Indexer: &memdb.UUIDFieldIndex{Field: "UID"}},
				"name": {Name: "name", Unique: true, Indexer: &memdb.StringFieldIndex{Field: "Name"}},
			},
		},
		"service_account_assertion_replay": {
			Name: "service_account_assertion_replay",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {
					Name:    "id",
					Unique:  true,
					Indexer: &memdb.StringFieldIndex{Field: "JTIDigest"},
				},
				"expires_at": {
					Name:    "expires_at",
					Unique:  false,
					Indexer: &memdb.StringFieldIndex{Field: "ExpiresAtIndex"},
				},
			},
		},
		"owner_reference": {
			Name: "owner_reference",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {
					Name:    "id",
					Unique:  true,
					Indexer: &memdb.StringFieldIndex{Field: "ID"},
				},
				"owner_block": {
					Name:   "owner_block",
					Unique: false,
					Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
						&memdb.StringFieldIndex{Field: "Namespace"},
						ownerReferenceRepositoryIndex{},
						&memdb.StringFieldIndex{Field: "OwnerUID"},
						&memdb.StringFieldIndex{Field: "BlockKey"},
					}},
				},
				"owner_uid": {
					Name:    "owner_uid",
					Unique:  false,
					Indexer: &memdb.StringFieldIndex{Field: "OwnerUID"},
				},
				"owner_product": {
					Name:   "owner_product",
					Unique: false,
					Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
						&memdb.StringFieldIndex{Field: "Namespace"},
						ownerReferenceRepositoryIndex{},
						&memdb.StringFieldIndex{Field: "OwnerUID"},
						&memdb.StringFieldIndex{Field: "DependentKind"},
						&memdb.StringFieldIndex{Field: "BlockKey"},
					}},
				},
				"dependent": {
					Name:   "dependent",
					Unique: false,
					Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
						&memdb.StringFieldIndex{Field: "DependentKind"},
						&memdb.StringFieldIndex{Field: "DependentUID"},
					}},
				},
			},
		},
		"product_variant": resourceTableSchema("product_variant", map[string]*memdb.IndexSchema{
			"namespace_order":   {Name: "namespace_order", Indexer: variantOrderIndex{kind: "namespace"}},
			"parent_name_order": {Name: "parent_name_order", Indexer: variantOrderIndex{kind: "parent-name"}},
			"product_uid_order": {Name: "product_uid_order", AllowMissing: true, Indexer: variantOrderIndex{kind: "product-uid"}},
			"global_order":      {Name: "global_order", Indexer: variantOrderIndex{kind: "global"}},
			"sku_namespace": {
				Name:         "sku_namespace",
				Unique:       true,
				AllowMissing: true,
				Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
					&memdb.StringFieldIndex{Field: "Namespace"},
					&memdb.StringFieldIndex{Field: "SKU"},
				}},
			},
			"product_ref": {
				Name:   "product_ref",
				Unique: false,
				Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
					&memdb.StringFieldIndex{Field: "Namespace"},
					&memdb.StringFieldIndex{Field: "ProductRefName"},
				}},
			},
			"repository_id": optionalStringIndex("repository_id", "RepositoryID"),
		}),
		"collection": resourceTableSchema("collection", map[string]*memdb.IndexSchema{
			"repository_id": optionalStringIndex("repository_id", "RepositoryID"),
		}),
		"namespaces": {
			Name: "namespaces",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {
					Name:    "id",
					Unique:  true,
					Indexer: &memdb.UUIDFieldIndex{Field: "UID"},
				},
				"name": {
					Name:    "name",
					Unique:  true,
					Indexer: &memdb.StringFieldIndex{Field: "Name"},
				},
				"tier": optionalStringIndex("tier", "Tier"),
			},
		},
		"deleted_repository": {
			Name: "deleted_repository",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {Name: "id", Unique: true, Indexer: &memdb.UUIDFieldIndex{Field: "UID"}},
			},
		},
		"repository": {
			Name: "repository",
			Indexes: map[string]*memdb.IndexSchema{
				"namespace_created": {
					Name: "namespace_created", Unique: true, Indexer: repositoryNamespaceOrderIndex{},
				},
				"id": {
					Name:    "id",
					Unique:  true,
					Indexer: &memdb.UUIDFieldIndex{Field: "UID"},
				},
				"namespace": {
					Name:    "namespace",
					Unique:  false,
					Indexer: &memdb.StringFieldIndex{Field: "Namespace"},
				},
				"name_namespace": {
					Name:   "name_namespace",
					Unique: true,
					Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
						&memdb.StringFieldIndex{Field: "Namespace"},
						&memdb.StringFieldIndex{Field: "Name"},
					}},
				},
			},
		},
		"namespace_mapping": {
			Name: "namespace_mapping",
			Indexes: map[string]*memdb.IndexSchema{
				"id": {
					Name:   "id",
					Unique: true,
					Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
						&memdb.StringFieldIndex{Field: "Namespace"},
						&memdb.StringFieldIndex{Field: "Name"},
					}},
				},
				"repository_id": {
					Name:    "repository_id",
					Unique:  true,
					Indexer: &memdb.UUIDFieldIndex{Field: "RepositoryID"},
				},
			},
		},
	},
}

func resourceTableSchema(name string, extra map[string]*memdb.IndexSchema) *memdb.TableSchema {
	indexes := map[string]*memdb.IndexSchema{
		"id": {
			Name:    "id",
			Unique:  true,
			Indexer: &memdb.UUIDFieldIndex{Field: "UID"},
		},
		"name_namespace": {
			Name:   "name_namespace",
			Unique: true,
			Indexer: &memdb.CompoundIndex{Indexes: []memdb.Indexer{
				&memdb.StringFieldIndex{Field: "Namespace"},
				&memdb.StringFieldIndex{Field: "Name"},
			}},
		},
		"namespace": {
			Name:    "namespace",
			Unique:  false,
			Indexer: &memdb.StringFieldIndex{Field: "Namespace"},
		},
	}
	maps.Copy(indexes, extra)
	return &memdb.TableSchema{Name: name, Indexes: indexes}
}

func optionalStringIndex(name, field string) *memdb.IndexSchema {
	return &memdb.IndexSchema{
		Name:         name,
		Unique:       false,
		AllowMissing: true,
		Indexer:      &memdb.StringFieldIndex{Field: field},
	}
}
