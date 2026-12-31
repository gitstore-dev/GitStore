// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package catalog

import "time"

// ProductResource is the top-level envelope parsed from a product Markdown
// file's YAML frontmatter. Only author-writable fields are present here;
// status and read-only metadata fields are stored in the datastore and merged
// at read time.
type ProductResource struct {
	APIVersion string      `yaml:"apiVersion" validate:"required,eq=catalog.gitstore.dev/v1beta1"`
	Kind       string      `yaml:"kind"       validate:"required,eq=Product"`
	Metadata   ObjectMeta  `yaml:"metadata"   validate:"required"`
	Spec       ProductSpec `yaml:"spec"`
}

// ObjectMeta is the full Kubernetes-style resource metadata for a catalog resource.
//
// Author-writable fields (Name, Namespace, Labels, Annotations) may appear in
// committed frontmatter YAML. System-managed fields (UID through Finalizers) are
// written by the ingest pipeline and stored in the datastore only; preParseChecks
// rejects them when present in author-committed files.
type ObjectMeta struct {
	// Author-writable
	Name        string            `yaml:"name"        validate:"required"`
	Namespace   string            `yaml:"namespace,omitempty"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
	// System-managed (read-only; populated from datastore at read time)
	UID               string           `yaml:"uid,omitempty"`
	ResourceVersion   string           `yaml:"resourceVersion,omitempty"`
	Generation        int64            `yaml:"generation,omitempty"`
	CreationTimestamp time.Time        `yaml:"creationTimestamp,omitempty"`
	Revision          string           `yaml:"revision,omitempty"`
	OwnerReferences   []OwnerReference `yaml:"ownerReferences,omitempty"`
	Finalizers        []string         `yaml:"finalizers,omitempty"`
}

// ProductSpec is the author-controlled declarative specification for a product.
type ProductSpec struct {
	Title       string                    `yaml:"title"      validate:"required,max=200"`
	CategoryRef *ObjectReference          `yaml:"categoryRef"`
	Tags        []string                  `yaml:"tags"`
	Media       []MediaDefinition         `yaml:"media"               validate:"omitempty,dive"`
	Options     []ProductOptionDefinition `yaml:"options" json:"options,omitempty" validate:"omitempty,max=32,dive"`
	Lifecycle   ProductLifecycleSpec      `yaml:"lifecycle"`
}

// ProductLifecycleSpec is author-owned desired lifecycle state. Runtime
// deletion metadata remains system-owned on the enclosing Product record.
type ProductLifecycleSpec struct {
	State string `yaml:"state" validate:"omitempty,oneof=ACTIVE RETIRED"`
}

// ObjectReference is a pointer to another catalogue resource.
type ObjectReference struct {
	APIVersion      string `yaml:"apiVersion"`
	Kind            string `yaml:"kind"`
	Name            string `yaml:"name"      validate:"required"`
	Namespace       string `yaml:"namespace"`
	UID             string `yaml:"uid"`
	ResourceVersion string `yaml:"resourceVersion"`
	FieldPath       string `yaml:"fieldPath"`
}

// MediaDefinition is a product media slot referencing a File resource.
type MediaDefinition struct {
	FileRef FileReference `yaml:"fileRef" validate:"required"`
}

// FileReference identifies a File resource by name and kind.
type FileReference struct {
	Name     string `yaml:"name" validate:"required"`
	Kind     string `yaml:"kind" validate:"required"`
	Optional bool   `yaml:"optional"`
}

// ProductOptionDefinition binds a stable Product-local key to an owned definition.
type ProductOptionDefinition struct {
	Key    string                 `yaml:"key" json:"key" validate:"required"`
	Inline InlineChoiceDefinition `yaml:"inline" json:"inline"`
}

type InlineChoiceDefinition struct {
	Title    string                  `yaml:"title" json:"title" validate:"required,max=200"`
	DataType ProductOptionDataType   `yaml:"dataType" json:"dataType" validate:"required,eq=Choice"`
	Values   []ChoiceValueDefinition `yaml:"values" json:"values" validate:"max=256,dive"`
}

type ChoiceValueDefinition struct {
	Key   string `yaml:"key" json:"key" validate:"required"`
	Title string `yaml:"title" json:"title" validate:"required,max=200"`
}
