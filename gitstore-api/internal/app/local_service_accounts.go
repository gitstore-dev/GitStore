// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

type configuredServiceAccountLookup struct {
	serviceAccountStore
	accounts map[string]*datastore.ServiceAccount
}

func (s *configuredServiceAccountLookup) GetServiceAccountBySubject(ctx context.Context, name string) (*datastore.ServiceAccount, error) {
	account, err := s.serviceAccountStore.GetServiceAccountBySubject(ctx, name)
	if err != nil || account == nil || account.CreationActor != datastore.LocalServiceAccountActor {
		return account, err
	}
	configured := s.accounts[name]
	if configured == nil || datastore.ValidateLocalServiceAccount(account, configured) != nil {
		return nil, datastore.ErrNotFound
	}
	return account, nil
}

func (s *configuredServiceAccountLookup) setAccounts(accounts []staticusers.LocalServiceAccount) {
	s.accounts = make(map[string]*datastore.ServiceAccount, len(accounts))
	for _, account := range localServiceAccountRecords(accounts) {
		s.accounts[account.Name] = account
	}
}

func provisionLocalServiceAccounts(ctx context.Context, store datastore.Datastore, accounts []staticusers.LocalServiceAccount) error {
	if len(accounts) == 0 {
		return nil
	}
	manager, ok := store.(datastore.LocalServiceAccountManager)
	if !ok {
		return fmt.Errorf("datastore does not support safe configured ServiceAccount provisioning")
	}
	return manager.ProvisionLocalServiceAccounts(ctx, localServiceAccountRecords(accounts))
}

func localServiceAccountRecords(accounts []staticusers.LocalServiceAccount) []*datastore.ServiceAccount {
	now := time.Now().UTC()
	configured := make([]*datastore.ServiceAccount, 0, len(accounts))
	for _, account := range accounts {
		keys := make([]datastore.ServiceAccountPublicKey, 0, len(account.PublicKeys))
		for _, key := range account.PublicKeys {
			keys = append(keys, datastore.ServiceAccountPublicKey{
				KeyID: key.KID, Algorithm: key.Algorithm, PublicKey: append([]byte(nil), key.PublicKey...), EnrolledAt: now,
			})
		}
		configured = append(configured, &datastore.ServiceAccount{
			UID: account.ID, Name: account.Name, Generation: 1, ResourceVersion: "1",
			CreationTimestamp: now, UpdateTimestamp: now,
			CreationActor: datastore.LocalServiceAccountActor, UpdateActor: datastore.LocalServiceAccountActor,
			PublicKeys: keys,
		})
	}
	return configured
}
