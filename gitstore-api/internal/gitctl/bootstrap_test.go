// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package gitctl

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/nodeid"
	"github.com/pelletier/go-toml/v2"
	"gopkg.in/yaml.v3"
)

func bootstrapCommand(args ...string) (int, string) {
	var out, err bytes.Buffer
	code := Run(args, strings.NewReader(""), &out, &err)
	return code, out.String() + err.String()
}

func TestLocalControllerOpaqueID(t *testing.T) {
	data, err := os.ReadFile("../../../config/users.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Users map[string]struct {
			ID   string `yaml:"id"`
			Kind string `yaml:"kind"`
		} `yaml:"users"`
	}
	if err := yaml.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	controller := fixture.Users["gitstore-controller-manager"]
	if controller.Kind != "ServiceAccount" || controller.ID != "f56ad288-e5c8-4e51-9ba9-661dd6003bba" {
		t.Fatal("local controller fixture has unexpected identity")
	}
	opaque := nodeid.Encode(controller.Kind, controller.ID)
	data, err = os.ReadFile("../../../config/config.toml")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Controller struct {
			ServiceAccount struct {
				UID string `toml:"uid"`
			} `toml:"serviceaccount"`
		} `toml:"controller"`
	}
	if err := toml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	if config.Controller.ServiceAccount.UID != opaque {
		t.Error("Compose controller ID does not match the configured ServiceAccount")
	}
	data, err = os.ReadFile("../../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("\nCONTROLLER_SERVICEACCOUNT_UID ?= "+opaque+"\n")) {
		t.Error("native controller ID does not match the configured ServiceAccount")
	}
}

func TestBootstrapHelpIncludesPublicKeyPath(t *testing.T) {
	code, output := bootstrapCommand()
	if code != 2 || !strings.Contains(output, "--public-key-path") {
		t.Fatalf("bootstrap public-key option missing from help: %s", output)
	}
}

func TestBootstrapPublishesMatchingPublicKey(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "private", "key.pem")
	record := filepath.Join(root, "private", "record.json")
	public := filepath.Join(root, "public", "controller.pem")
	args := []string{"bootstrap", "controller", "--private-key-path", key, "--record-output-path", record, "--key-id", "controller-key", "--public-key-path", public}
	for range 2 {
		if code, output := bootstrapCommand(args...); code != 0 {
			t.Fatal(output)
		}
		// The first publish must already be readable: the API starts right after it.
		if info, err := os.Stat(public); err != nil || info.Mode().Perm() != 0644 {
			t.Fatal("public key must be readable by the API")
		}
	}
	privatePEM, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := parseEnrollmentPrivateKey(privatePEM)
	if err != nil {
		t.Fatal(err)
	}
	publicPEM, err := os.ReadFile(public)
	if err != nil {
		t.Fatal(err)
	}
	block, rest := pem.Decode(publicPEM)
	if block == nil || block.Type != "PUBLIC KEY" || len(rest) != 0 {
		t.Fatal("invalid public PEM")
	}
	expected, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil || !bytes.Equal(block.Bytes, expected) {
		t.Fatal("published public key does not match private key")
	}
	withWhitespace := append(bytes.Clone(publicPEM), '\n')
	if err := os.WriteFile(public, withWhitespace, 0644); err != nil {
		t.Fatal(err)
	}
	if code, output := bootstrapCommand(args...); code != 0 {
		t.Fatal(output)
	}
	if retained, err := os.ReadFile(public); err != nil || !bytes.Equal(retained, withWhitespace) {
		t.Fatal("equivalent public key was replaced")
	}
	if err := os.Remove(public); err != nil {
		t.Fatal(err)
	}
	if code, output := bootstrapCommand(args...); code != 0 {
		t.Fatal(output)
	}
	if restored, err := os.ReadFile(public); err != nil || !bytes.Equal(restored, publicPEM) {
		t.Fatal("public key was not restored from the existing private key")
	}
}

func TestBootstrapPublicKeyConflictsPreserveMaterial(t *testing.T) {
	for _, scenario := range []string{"mismatch", "symlink", "missing-private", "path-overlap"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			key, record, public := filepath.Join(root, "key"), filepath.Join(root, "record"), filepath.Join(root, "public")
			args := []string{"bootstrap", "controller", "--private-key-path", key, "--record-output-path", record, "--key-id", "key", "--public-key-path", public}
			if code, output := bootstrapCommand(args...); code != 0 {
				t.Fatal(output)
			}
			switch scenario {
			case "mismatch":
				otherPublic, _, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				otherDER, err := x509.MarshalPKIXPublicKey(otherPublic)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(public, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: otherDER}), 0644); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(public, public+".target"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(public+".target", public); err != nil {
					t.Fatal(err)
				}
			case "missing-private":
				if err := os.Remove(key); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(record); err != nil {
					t.Fatal(err)
				}
			case "path-overlap":
				args[len(args)-1] = key
			}
			beforePublic, _ := os.ReadFile(public)
			beforeRecord, _ := os.ReadFile(record)
			beforeKey, _ := os.ReadFile(key)
			code, output := bootstrapCommand(args...)
			if (scenario == "path-overlap" && code != 2) || (scenario != "path-overlap" && code != 1) {
				t.Fatalf("unexpected result %d: %s", code, output)
			}
			afterPublic, _ := os.ReadFile(public)
			afterRecord, _ := os.ReadFile(record)
			afterKey, _ := os.ReadFile(key)
			if !bytes.Equal(beforePublic, afterPublic) || !bytes.Equal(beforeRecord, afterRecord) || !bytes.Equal(beforeKey, afterKey) {
				t.Fatal("conflict changed existing material")
			}
			if scenario == "missing-private" {
				if _, err := os.Stat(key); !os.IsNotExist(err) {
					t.Fatal("missing private key was replaced")
				}
			}
		})
	}
}

func TestBootstrapIndependentPreparation(t *testing.T) {
	root := t.TempDir()
	apiKey := filepath.Join(root, "api", "issuer.pem")
	controllerKey := filepath.Join(root, "controller", "key.pem")
	record := filepath.Join(root, "controller", "record.json")
	commands := [][]string{
		{"bootstrap", "api", "--private-key-path", apiKey, "--owner-uid", fmt.Sprint(os.Getuid()), "--owner-gid", fmt.Sprint(os.Getgid())},
		{"bootstrap", "controller", "--private-key-path", controllerKey, "--record-output-path", record, "--key-id", "controller-key"},
	}
	for _, args := range commands {
		if code, output := bootstrapCommand(args...); code != 0 {
			t.Fatalf("preparation code=%d: %s", code, output)
		}
	}
	before := make(map[string][]byte)
	for _, path := range []string{apiKey, controllerKey, record} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = data
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("output must be private: %v", err)
		}
	}
	if bytes.Equal(before[apiKey], before[controllerKey]) {
		t.Fatal("API and controller must have distinct keys")
	}
	if _, err := os.Stat(filepath.Join(root, "api", "record.json")); !os.IsNotExist(err) {
		t.Fatal("API preparation must not create controller material")
	}
	for _, args := range commands {
		if code, output := bootstrapCommand(args...); code != 0 || strings.Contains(output, "PRIVATE KEY") {
			t.Fatalf("repeat preparation code=%d: %s", code, output)
		}
	}
	for path, expected := range before {
		got, _ := os.ReadFile(path)
		if !bytes.Equal(got, expected) {
			t.Fatal("repeat preparation changed existing material")
		}
	}
	// Accept the original Compose script's field ordering and trailing newline.
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(before[record], &envelope); err != nil {
		t.Fatal(err)
	}
	var values map[string]string
	if err := json.Unmarshal(envelope["values"], &values); err != nil {
		t.Fatal(err)
	}
	legacy := fmt.Sprintf("{\"format\":\"serviceaccount-signing-key/v1\",\"values\":{\"privateKey\":%q,\"keyID\":%q}}\n", values["privateKey"], values["keyID"])
	if err := os.WriteFile(record, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	// The old Compose shell redirection could leave this record mode 0644.
	if err := os.Chmod(record, 0644); err != nil {
		t.Fatal(err)
	}
	if code, output := bootstrapCommand(commands[1]...); code != 0 {
		t.Fatalf("legacy record rejected: %s", output)
	}
	retained, _ := os.ReadFile(record)
	if string(retained) != legacy {
		t.Fatal("preparation rewrote an existing valid record")
	}
	if info, err := os.Stat(record); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("preparation did not make the existing record private")
	}
}

func TestBootstrapRefusesUnsafeOrInconsistentMaterial(t *testing.T) {
	for _, scenario := range []string{"bad-key", "symlink-key", "missing-key", "changed-kid", "duplicate-record-field", "symlink-record", "directory-key"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			key, record := filepath.Join(root, "key.pem"), filepath.Join(root, "record.json")
			args := []string{"bootstrap", "controller", "--private-key-path", key, "--record-output-path", record, "--key-id", "key-1"}
			if code, output := bootstrapCommand(args...); code != 0 {
				t.Fatal(output)
			}
			switch scenario {
			case "bad-key":
				_ = os.WriteFile(key, []byte("PRIVATE-MARKER"), 0600)
			case "symlink-key", "symlink-record":
				path := key
				if scenario == "symlink-record" {
					path = record
				}
				if err := os.Rename(path, path+".target"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".target", path); err != nil {
					t.Fatal(err)
				}
			case "missing-key":
				_ = os.Remove(key)
			case "changed-kid":
				args[len(args)-1] = "different-key"
			case "duplicate-record-field":
				data, _ := os.ReadFile(record)
				data = append([]byte(`{"format":"serviceaccount-signing-key/v1",`), data[1:]...)
				_ = os.WriteFile(record, data, 0600)
			case "directory-key":
				_ = os.Remove(key)
				_ = os.Mkdir(key, 0700)
			}
			before, _ := os.ReadFile(record)
			if code, output := bootstrapCommand(args...); code != 1 || strings.Contains(output, "PRIVATE-MARKER") || strings.Contains(output, "PRIVATE KEY") {
				t.Fatalf("unsafe preparation code=%d: %s", code, output)
			}
			after, _ := os.ReadFile(record)
			if !bytes.Equal(before, after) {
				t.Fatal("failed preparation modified the record")
			}
			if scenario == "missing-key" {
				if _, err := os.Stat(key); !os.IsNotExist(err) {
					t.Fatal("preparation generated a replacement for a lost enrolled key")
				}
			}
			leftovers, _ := filepath.Glob(filepath.Join(root, ".bootstrap-*"))
			if len(leftovers) != 0 {
				t.Fatal("temporary private files leaked")
			}
		})
	}
}

func TestBootstrapConcurrentPreparationAndValidation(t *testing.T) {
	root := t.TempDir()
	key, record := filepath.Join(root, "key.pem"), filepath.Join(root, "record.json")
	public := filepath.Join(root, "public.pem")
	args := []string{"bootstrap", "controller", "--private-key-path", key, "--record-output-path", record, "--key-id", "key-1", "--public-key-path", public}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if code, output := bootstrapCommand(args...); code != 0 {
				t.Errorf("concurrent preparation: %s", output)
			}
		})
	}
	wg.Wait()
	for _, invalid := range [][]string{
		{"bootstrap"}, {"bootstrap", "unknown"},
		{"bootstrap", "api", "--private-key-path", "relative.pem"},
		{"bootstrap", "api", "--private-key-path", key, "--owner-uid", "-2"},
		{"bootstrap", "controller", "--private-key-path", key, "--record-output-path", key, "--key-id", "key-1"},
		{"bootstrap", "api", "--private-key-path", key, "--record-output-path", record},
	} {
		if code, _ := bootstrapCommand(invalid...); code != 2 {
			t.Fatalf("invalid arguments accepted: %v", invalid)
		}
	}
}

func TestEnrollmentWritesIndependentControllerTOML(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "controller.pem")
	identity := filepath.Join(root, "identity", "controller.toml")
	uid := "uid-one"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing administrative authentication")
		}
		_, _ = fmt.Fprintf(w, `{"data":{"createServiceAccount":{"serviceAccount":{"metadata":{"uid":%q}}}}}`, uid)
	}))
	defer server.Close()
	t.Setenv("BOOTSTRAP_TOKEN", "test-token")
	args := []string{"enroll-serviceaccount", "--api-url", server.URL, "--name", "manager", "--key-id", "key-1", "--private-key-path", key, "--identity-output-path", identity, "--identity-output-format", "toml"}
	if code, output := bootstrapCommand(args...); code != 0 {
		t.Fatal(output)
	}
	data, _ := os.ReadFile(identity)
	if string(data) != "[controller.serviceaccount]\nuid = \"uid-one\"\n" {
		t.Fatal("identity is not a controller configuration overlay")
	}
	if err := requireEnrollmentIdentity(identity, "toml"); err != nil {
		t.Fatal(err)
	}
	uid = "uid-two"
	if code, _ := bootstrapCommand(args...); code != 1 {
		t.Fatal("silently replaced the saved ServiceAccount identity")
	}
	if code, output := bootstrapCommand(append(args, "--replace-identity")...); code != 0 {
		t.Fatal(output)
	}
	if got, _ := os.ReadFile(identity); string(got) != string(identityBytes(uid, "toml")) {
		t.Fatal("explicit identity replacement failed")
	}
	if err := os.WriteFile(identity, []byte("unrelated config"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _ := bootstrapCommand(append(args, "--replace-identity")...); code != 1 {
		t.Fatal("explicit replacement overwrote an unrelated file")
	}
}
