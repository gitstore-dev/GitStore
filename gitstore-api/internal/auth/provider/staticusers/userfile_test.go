// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package staticusers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddUserPreservesCommentsOrderAndMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.yaml")
	original := "# operator comment\napiVersion: authentication.gitstore.dev/v1beta1\nkind: SimpleAuthenticationConfiguration\nusers:\n  alice:\n    id: " + testActorID("alice") + "\n    kind: Staff\n    passwordHash: " + testPasswordHash(t) + "\n    fullName: Alice\n    primaryEmail: alice@example.test\n    groups: []\n"
	if err := os.WriteFile(path, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := AddUser(path, "bob", UserEntry{PasswordHash: testPasswordHash(t), FullName: "Bob", PrimaryEmail: "bob@example.test"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	if !strings.Contains(text, "# operator comment") || strings.Index(text, "alice") > strings.Index(text, "bob") {
		t.Fatalf("comments or order not preserved:\n%s", text)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o640 {
		t.Fatalf("mode = %o, want 640", got)
	}
}

func TestAddUserRejectsDuplicate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.yaml")
	if err := os.WriteFile(path, testUsersYAML(testHumanActorYAML("alice", testPasswordHash(t))), 0o600); err != nil {
		t.Fatal(err)
	}
	err := AddUser(path, "alice", UserEntry{PasswordHash: testPasswordHash(t), FullName: "Alice", PrimaryEmail: "alice@example.test"})
	if !errors.Is(err, ErrUserExists) {
		t.Fatalf("AddUser() error = %v, want ErrUserExists", err)
	}
}
