// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"net"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestScyllaClusterPreservesContactPointPorts(t *testing.T) {
	cluster, err := scyllaCluster(config.ScyllaConfig{Hosts: []string{" db-a:19042 ", "[::1]:29042", "db-c"}})
	require.NoError(t, err)
	require.Equal(t, []string{"db-a:19042", "[::1]:29042", "db-c"}, cluster.Hosts)
	require.Equal(t, 9042, cluster.Port)

	cluster, err = scyllaCluster(config.ScyllaConfig{Hosts: []string{"db-a:19042", "db-b:19042"}})
	require.NoError(t, err)
	require.Equal(t, []string{"db-a:19042", "db-b:19042"}, cluster.Hosts)
	require.Equal(t, 19042, cluster.Port)

	_, err = scyllaCluster(config.ScyllaConfig{Hosts: []string{"db-a:65536"}})
	require.ErrorContains(t, err, "invalid contact point")
}

func TestScyllaClusterTranslatesOnlyMappedDiscoveredNodes(t *testing.T) {
	cluster, err := scyllaCluster(config.ScyllaConfig{AddressTranslations: []string{
		"10.0.0.1=127.0.0.1:19042", "10.0.0.2=[::1]:29042",
	}})
	require.NoError(t, err)
	translator := cluster.AddressTranslator.(gocql.AddressTranslatorV2)
	for _, tc := range []struct {
		name, ip, translated string
		port                 uint16
		seed                 bool
	}{
		{"seed remains explicit", "10.0.0.1", "10.0.0.1:9042", 9042, true},
		{"first peer", "10.0.0.1", "127.0.0.1:19042", 9042, false},
		{"second peer", "10.0.0.2", "[::1]:29042", 9042, false},
		{"unmapped peer", "10.0.0.3", "10.0.0.3:9042", 9042, false},
		{"shard port not rewritten", "10.0.0.1", "127.0.0.1:19043", 19043, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := gocql.HostInfoBuilder{Port: 9042}
			if !tc.seed {
				builder.HostId = "ca4f2028-6450-477a-ba75-bfd0b2c9a290"
			}
			host := builder.Build()
			addr, err := translator.TranslateHost(&host, gocql.AddressPort{Address: net.ParseIP(tc.ip), Port: tc.port})
			require.NoError(t, err)
			require.Equal(t, tc.translated, addr.ToNetAddr())
		})
	}
	_, err = scyllaCluster(config.ScyllaConfig{AddressTranslations: []string{"10.0.0.1=127.0.0.1:0"}})
	require.ErrorContains(t, err, "invalid address translation")
	_, err = scyllaCluster(config.ScyllaConfig{AddressTranslations: []string{
		"10.0.0.1=127.0.0.1:19042", "::ffff:10.0.0.1=127.0.0.1:29042",
	}})
	require.ErrorContains(t, err, "duplicate address translation")
}
