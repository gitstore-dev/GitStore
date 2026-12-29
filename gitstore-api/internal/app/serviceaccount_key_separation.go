// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/serviceaccountassertion"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/serviceaccountjwt"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
)

func validateServiceAccountKeySeparation(providers []auth.AuthNProvider, local *staticusers.StaticUsersProvider) error {
	var issuer *serviceaccountjwt.Provider
	for _, provider := range providers {
		if p, ok := provider.(*serviceaccountjwt.Provider); ok {
			issuer = p
			break
		}
	}
	if issuer == nil {
		return nil
	}
	for _, provider := range providers {
		if assertion, ok := provider.(*serviceaccountassertion.Provider); ok {
			assertion.SetIssuerKeyChecker(issuer)
		}
	}
	if local == nil {
		return nil
	}
	for _, account := range local.LocalServiceAccounts() {
		for _, key := range account.PublicKeys {
			conflict, err := issuer.IsIssuerPublicKey(key.PublicKey)
			if err != nil {
				return fmt.Errorf("validate ServiceAccount %q public key: %w", account.Name, err)
			}
			if conflict {
				return fmt.Errorf("ServiceAccount %q key %q must differ from every API token issuer key", account.Name, key.KID)
			}
		}
	}
	return nil
}
