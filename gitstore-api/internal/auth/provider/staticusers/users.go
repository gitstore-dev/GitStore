// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors
package staticusers

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"
)

const (
	authenticationAPIVersion = "authentication.gitstore.dev/v1beta1"
	authenticationConfigKind = "SimpleAuthenticationConfiguration"
)

var groupNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// UserEntry is one actor in the local authentication configuration. Its map
// key is the actor's stable login/name; ID is the configured actor ID.
type UserEntry struct {
	ID           string           `yaml:"id"`
	Kind         string           `yaml:"kind"`
	PasswordHash string           `yaml:"passwordHash,omitempty"`
	FullName     string           `yaml:"fullName,omitempty"`
	PrimaryEmail string           `yaml:"primaryEmail,omitempty"`
	Groups       []string         `yaml:"groups,omitempty"`
	PublicKeys   []PublicKeyEntry `yaml:"publicKeys,omitempty"`
	loadedKeys   []LocalServiceAccountPublicKey
}

// PublicKeyEntry references one public key file for a local ServiceAccount.
type PublicKeyEntry struct {
	KID           string `yaml:"kid"`
	Algorithm     string `yaml:"algorithm"`
	PublicKeyFile string `yaml:"publicKeyFile"`
}

type userConfiguration struct {
	APIVersion string               `yaml:"apiVersion"`
	Kind       string               `yaml:"kind"`
	Users      map[string]UserEntry `yaml:"users"`
}

// LocalServiceAccountPublicKey contains the parsed DER SubjectPublicKeyInfo
// bytes for a local public key. The returned bytes are independent copies.
type LocalServiceAccountPublicKey struct {
	KID       string
	Algorithm string
	PublicKey []byte
}

// LocalServiceAccount is a read-only snapshot of a locally configured account.
// It deliberately has no datastore dependency or mutation methods.
type LocalServiceAccount struct {
	ID         string
	Name       string
	PublicKeys []LocalServiceAccountPublicKey
}

func loadUsers(path string) (map[string]UserEntry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, usersFileError(path, "the users file could not be read", "create it with apiVersion authentication.gitstore.dev/v1beta1 and a users map", err)
	}
	return parseUsers(path, b)
}

func parseUsers(path string, b []byte) (map[string]UserEntry, error) {
	document, err := parseConfiguration(path, b)
	if err != nil {
		return nil, err
	}
	return document.Users, nil
}

// LoadLocalServiceAccounts reads and validates the configured local
// ServiceAccounts and their PEM public keys without consulting or mutating a
// datastore. Relative publicKeyFile paths are resolved beside the YAML file.
func LoadLocalServiceAccounts(path string) ([]LocalServiceAccount, error) {
	users, err := loadUsers(path)
	if err != nil {
		return nil, err
	}
	return localServiceAccounts(users), nil
}

func localServiceAccounts(users map[string]UserEntry) []LocalServiceAccount {
	names := make([]string, 0)
	for name, user := range users {
		if user.Kind == "ServiceAccount" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	accounts := make([]LocalServiceAccount, 0, len(names))
	for _, name := range names {
		user := users[name]
		keys := make([]LocalServiceAccountPublicKey, len(user.loadedKeys))
		for i, key := range user.loadedKeys {
			keys[i] = key
			keys[i].PublicKey = append([]byte(nil), key.PublicKey...)
		}
		accounts = append(accounts, LocalServiceAccount{ID: user.ID, Name: name, PublicKeys: keys})
	}
	return accounts
}

func parseConfiguration(path string, b []byte) (userConfiguration, error) {
	var configuration userConfiguration
	var document yaml.Node
	if err := yaml.Unmarshal(b, &document); err != nil {
		return configuration, usersFileError(path, "the YAML is malformed", "fix the YAML syntax", err)
	}
	if err := validateYAMLNode(&document); err != nil {
		return configuration, usersFileError(path, "the YAML contains duplicate keys or aliases", "remove duplicate keys and aliases", err)
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return configuration, usersFileError(path, "the document root must be a mapping", "use the versioned authentication configuration envelope", nil)
	}

	decoder := yaml.NewDecoder(bytes.NewReader(b))
	decoder.KnownFields(true)
	if err := decoder.Decode(&configuration); err != nil {
		return configuration, usersFileError(path, "the configuration contains unknown fields or invalid values", "use only the documented authentication configuration fields", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple YAML documents are not supported")
		}
		return configuration, usersFileError(path, "the configuration contains multiple YAML documents", "keep exactly one document", err)
	}
	if configuration.APIVersion != authenticationAPIVersion {
		return configuration, usersFileError(path, fmt.Sprintf("apiVersion %q is unsupported", configuration.APIVersion), "set apiVersion: authentication.gitstore.dev/v1beta1", nil)
	}
	if configuration.Kind != authenticationConfigKind {
		return configuration, usersFileError(path, fmt.Sprintf("kind %q is unsupported", configuration.Kind), "set kind: SimpleAuthenticationConfiguration", nil)
	}
	if len(configuration.Users) == 0 {
		return configuration, usersFileError(path, "no actors are configured", "add at least one entry under users:", nil)
	}
	if err := validateFieldPresence(path, document.Content[0]); err != nil {
		return configuration, err
	}
	if err := validateUsers(path, configuration.Users); err != nil {
		return configuration, err
	}
	return configuration, nil
}

func validateFieldPresence(path string, root *yaml.Node) error {
	users, err := mappingValue(root, "users")
	if err != nil || users.Kind != yaml.MappingNode {
		return usersFileError(path, "users must be a mapping", "use actor names as keys under users:", err)
	}
	for i := 0; i+1 < len(users.Content); i += 2 {
		name, actor := users.Content[i].Value, users.Content[i+1]
		if actor.Kind != yaml.MappingNode {
			return usersFileError(path, fmt.Sprintf("actor %q must be a mapping", name), "set actor fields beneath its name", nil)
		}
		kindNode, err := mappingValue(actor, "kind")
		if err != nil || kindNode.Kind != yaml.ScalarNode || kindNode.Tag != "!!str" {
			return usersFileError(path, fmt.Sprintf("kind for %q is required", name), "set kind to Staff, Customer, or ServiceAccount", err)
		}
		hasField := func(field string) bool {
			_, err := mappingValue(actor, field)
			return err == nil
		}
		if kindNode.Value == "ServiceAccount" {
			for _, field := range []string{"passwordHash", "fullName", "primaryEmail"} {
				if hasField(field) {
					return usersFileError(path, fmt.Sprintf("%s is not permitted for ServiceAccount %q", field, name), "remove human-only fields from ServiceAccounts", nil)
				}
			}
		} else if hasField("publicKeys") {
			return usersFileError(path, fmt.Sprintf("publicKeys are not permitted for human actor %q", name), "remove publicKeys; public keys belong only to ServiceAccounts", nil)
		}
		if hasField("groups") {
			groups, _ := mappingValue(actor, "groups")
			if groups.Kind != yaml.SequenceNode {
				return usersFileError(path, fmt.Sprintf("groups for %q must be a sequence", name), "use a YAML list of ordinary group names", nil)
			}
			for _, group := range groups.Content {
				if group.Kind != yaml.ScalarNode || group.Tag != "!!str" {
					return usersFileError(path, fmt.Sprintf("groups for %q must contain strings", name), "use a YAML list of ordinary group names", nil)
				}
			}
		}
		if hasField("publicKeys") {
			keys, _ := mappingValue(actor, "publicKeys")
			if keys.Kind != yaml.SequenceNode {
				return usersFileError(path, fmt.Sprintf("publicKeys for %q must be a sequence", name), "use a YAML list of key references", nil)
			}
		}
	}
	return nil
}

func validateYAMLNode(node *yaml.Node) error {
	if node == nil {
		return errors.New("nil YAML node")
	}
	if node.Kind == yaml.AliasNode {
		return errors.New("YAML aliases are not supported")
	}
	if node.Kind == yaml.MappingNode {
		seen := make(map[string]struct{}, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
				return errors.New("mapping keys must be strings")
			}
			if _, exists := seen[key.Value]; exists {
				return fmt.Errorf("duplicate mapping key %q", key.Value)
			}
			seen[key.Value] = struct{}{}
		}
	}
	for _, child := range node.Content {
		if err := validateYAMLNode(child); err != nil {
			return err
		}
	}
	return nil
}

func validateUsers(path string, users map[string]UserEntry) error {
	ids := make(map[string]string, len(users))
	for name, user := range users {
		if !validActorName(name) {
			return usersFileError(path, fmt.Sprintf("actor name %q is invalid", name), "use a non-empty name without whitespace, control characters, or reserved identity prefixes", nil)
		}
		if !validUUID(user.ID) {
			return usersFileError(path, fmt.Sprintf("id for %q is not a canonical UUID", name), "set id to a unique lowercase UUID", nil)
		}
		if previous, exists := ids[user.ID]; exists {
			return usersFileError(path, fmt.Sprintf("id %q is shared by %q and %q", user.ID, previous, name), "give each actor a unique id", nil)
		}
		ids[user.ID] = name
		if err := validateGroups(path, name, user.Groups); err != nil {
			return err
		}
		switch user.Kind {
		case "Staff", "Customer":
			if user.PasswordHash == "" || strings.TrimSpace(user.PasswordHash) != user.PasswordHash {
				return usersFileError(path, fmt.Sprintf("passwordHash for %q is required", name), "set passwordHash to a bcrypt hash for each human actor", nil)
			}
			if _, err := bcrypt.Cost([]byte(user.PasswordHash)); err != nil {
				return usersFileError(path, fmt.Sprintf("passwordHash for %q is not a valid bcrypt hash", name), "set passwordHash to a valid bcrypt hash", err)
			}
			if strings.TrimSpace(user.FullName) == "" || invalidText(user.FullName) {
				return usersFileError(path, fmt.Sprintf("fullName for %q is required", name), "set fullName to a non-empty display name", nil)
			}
			if !validEmail(user.PrimaryEmail) {
				return usersFileError(path, fmt.Sprintf("primaryEmail for %q is invalid", name), "set primaryEmail to a valid email address", nil)
			}
			if len(user.PublicKeys) != 0 {
				return usersFileError(path, fmt.Sprintf("publicKeys are not permitted for human actor %q", name), "remove publicKeys; public keys belong only to ServiceAccounts", nil)
			}
		case "ServiceAccount":
			if user.PasswordHash != "" || user.FullName != "" || user.PrimaryEmail != "" {
				return usersFileError(path, fmt.Sprintf("human fields are not permitted for ServiceAccount %q", name), "remove passwordHash, fullName, and primaryEmail from ServiceAccounts", nil)
			}
			if len(user.PublicKeys) == 0 {
				return usersFileError(path, fmt.Sprintf("publicKeys for ServiceAccount %q are required", name), "configure at least one supported public key", nil)
			}
			keys, err := readPublicKeys(path, name, user.PublicKeys)
			if err != nil {
				return usersFileError(path, fmt.Sprintf("public keys for ServiceAccount %q are invalid", name), "use supported PEM public keys and matching algorithms", err)
			}
			user.loadedKeys = keys
			users[name] = user
		default:
			return usersFileError(path, fmt.Sprintf("kind %q for %q is unsupported", user.Kind, name), "set kind to Staff, Customer, or ServiceAccount", nil)
		}
	}
	for name := range users {
		if other, collides := ids[name]; collides && other != name {
			return usersFileError(path, fmt.Sprintf("actor name %q collides with the id of %q", name, other), "use distinct actor names and ids", nil)
		}
	}
	return nil
}

func validActorName(name string) bool {
	return name != "" && len(name) <= 256 && utf8.ValidString(name) && strings.TrimSpace(name) == name &&
		!invalidText(name) && auth.ValidExternalUsername(name)
}

func validUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.String() == value
}

func invalidText(value string) bool {
	return !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0
}

func validEmail(value string) bool {
	if value == "" || strings.TrimSpace(value) != value || invalidText(value) {
		return false
	}
	address, err := mail.ParseAddress(value)
	return err == nil && address.Address == value && address.Name == ""
}

func validateGroups(path, name string, groups []string) error {
	seen := make(map[string]struct{}, len(groups))
	for _, group := range groups {
		if !groupNamePattern.MatchString(group) {
			return usersFileError(path, fmt.Sprintf("group %q for %q is invalid", group, name), "use ordinary group names without system: prefixes", nil)
		}
		if _, exists := seen[group]; exists {
			return usersFileError(path, fmt.Sprintf("group %q is duplicated for %q", group, name), "list each group once", nil)
		}
		seen[group] = struct{}{}
	}
	return nil
}

func readPublicKeys(path, name string, entries []PublicKeyEntry) ([]LocalServiceAccountPublicKey, error) {
	keys := make([]LocalServiceAccountPublicKey, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry.KID == "" || strings.TrimSpace(entry.KID) != entry.KID || invalidText(entry.KID) ||
			strings.ContainsAny(entry.KID, " :/") {
			return nil, fmt.Errorf("ServiceAccount %q has an invalid kid", name)
		}
		if _, exists := seen[entry.KID]; exists {
			return nil, fmt.Errorf("ServiceAccount %q repeats kid %q", name, entry.KID)
		}
		seen[entry.KID] = struct{}{}
		if entry.Algorithm != "Ed25519" && entry.Algorithm != "ECDSA-P256" {
			return nil, fmt.Errorf("ServiceAccount %q uses unsupported algorithm %q", name, entry.Algorithm)
		}
		if strings.TrimSpace(entry.PublicKeyFile) == "" || invalidText(entry.PublicKeyFile) {
			return nil, fmt.Errorf("ServiceAccount %q has an empty publicKeyFile", name)
		}
		keyPath := entry.PublicKeyFile
		if !filepath.IsAbs(keyPath) {
			keyPath = filepath.Join(filepath.Dir(path), keyPath)
		}
		pemBytes, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read publicKeyFile %q: %w", entry.PublicKeyFile, err)
		}
		block, rest := pem.Decode(pemBytes)
		if block == nil || len(bytes.TrimSpace(rest)) != 0 || block.Type != "PUBLIC KEY" {
			return nil, fmt.Errorf("publicKeyFile %q must contain exactly one PUBLIC KEY PEM block", entry.PublicKeyFile)
		}
		key, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse publicKeyFile %q: %w", entry.PublicKeyFile, err)
		}
		switch entry.Algorithm {
		case "Ed25519":
			if _, ok := key.(ed25519.PublicKey); !ok {
				return nil, fmt.Errorf("publicKeyFile %q does not contain an Ed25519 key", entry.PublicKeyFile)
			}
		case "ECDSA-P256":
			ecdsaKey, ok := key.(*ecdsa.PublicKey)
			if !ok || ecdsaKey.Curve != elliptic.P256() {
				return nil, fmt.Errorf("publicKeyFile %q does not contain an ECDSA P-256 key", entry.PublicKeyFile)
			}
		}
		keys = append(keys, LocalServiceAccountPublicKey{
			KID: entry.KID, Algorithm: entry.Algorithm, PublicKey: append([]byte(nil), block.Bytes...),
		})
	}
	return keys, nil
}

func usersFileError(path, problem, fix string, cause error) error {
	message := fmt.Sprintf("startup failed: invalid simple users file %q\n\n  Problem: %s\n\n  To fix: %s\n\n  See specs/060-local-multiuser-authn/quickstart.md for a worked example", path, problem, fix)
	if cause != nil {
		return fmt.Errorf("%s: %w", message, cause)
	}
	return errors.New(message)
}

func profileKind(kind string) auth.ProfileKind {
	switch kind {
	case "Staff":
		return auth.ProfileStaff
	case "Customer":
		return auth.ProfileCustomer
	case "ServiceAccount":
		return auth.ProfileServiceAccount
	default:
		return ""
	}
}

func profileGroups(user UserEntry) []string {
	groups := make([]string, 0, len(user.Groups)+1)
	for _, group := range user.Groups {
		groups = append(groups, "system:group:"+group)
	}
	switch profileKind(user.Kind) {
	case auth.ProfileStaff:
		groups = append(groups, "system:staff")
	case auth.ProfileCustomer:
		groups = append(groups, "system:customers")
	case auth.ProfileServiceAccount:
		groups = append(groups, "system:serviceaccounts")
	}
	return groups
}

func profileFor(name string, user UserEntry) *auth.UserProfile {
	return &auth.UserProfile{
		Subject: name, Username: name, DisplayName: user.FullName, Email: user.PrimaryEmail,
		Groups: profileGroups(user), Active: true, Kind: profileKind(user.Kind), Lifecycle: auth.ActorActive,
		Metadata: &auth.DirectoryMetadata{UID: user.ID, Name: name, Generation: 1, ResourceVersion: "1"},
		ServiceAccountUID: func() string {
			if user.Kind == "ServiceAccount" {
				return user.ID
			}
			return ""
		}(),
	}
}

func resolveUser(users map[string]UserEntry, subject string) (string, UserEntry, bool) {
	if user, ok := users[subject]; ok {
		return subject, user, true
	}
	if name, ok := strings.CutPrefix(subject, "system:serviceaccount:"); ok {
		if user, exists := users[name]; exists && user.Kind == "ServiceAccount" {
			return name, user, true
		}
	}
	for name, user := range users {
		if user.ID == subject {
			return name, user, true
		}
	}
	return "", UserEntry{}, false
}
