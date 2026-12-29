// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package staticusers

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func testPasswordHash(t *testing.T) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(hash)
}

func testActorID(name string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()
}

func testHumanActorYAML(name, hash string) string {
	return fmt.Sprintf(
		"  %q:\n    id: %s\n    kind: Staff\n    passwordHash: %q\n    fullName: %q\n    primaryEmail: %q\n    groups: []\n",
		name, testActorID(name), hash, name, name+"@example.test",
	)
}

func testUsersYAML(actors ...string) []byte {
	return []byte("apiVersion: authentication.gitstore.dev/v1beta1\nkind: SimpleAuthenticationConfiguration\nusers:\n" + strings.Join(actors, ""))
}
