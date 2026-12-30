// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package testutil

import (
	"fmt"
	"net"
	"strconv"

	"github.com/gocql/gocql"
)

// ScyllaFixtureCluster bootstraps a raw session to a single test-owned Scylla
// node, whose advertised address may not be reachable from the test host.
func ScyllaFixtureCluster(endpoint string) *gocql.ClusterConfig {
	endpoint = scyllaFixtureEndpoint(endpoint)
	host, portText, _ := net.SplitHostPort(endpoint)
	port, _ := strconv.Atoi(portText)
	ip := net.ParseIP(host)
	cluster := gocql.NewCluster(endpoint)
	cluster.DisableShardAwarePort = true
	cluster.AddressTranslator = gocql.AddressTranslatorFunc(func(net.IP, int) (net.IP, int) {
		return ip, port
	})
	return cluster
}

// ScyllaFixtureTranslations builds the static production configuration from
// the address advertised by the single-node raw fixture.
func ScyllaFixtureTranslations(session *gocql.Session, endpoint string) ([]string, error) {
	hosts := session.GetHosts()
	if len(hosts) != 1 {
		return nil, fmt.Errorf("expected one Scylla fixture node, discovered %d", len(hosts))
	}
	return []string{hosts[0].UntranslatedConnectAddress().String() + "=" + scyllaFixtureEndpoint(endpoint)}, nil
}

func scyllaFixtureEndpoint(endpoint string) string {
	if _, _, err := net.SplitHostPort(endpoint); err != nil {
		return net.JoinHostPort(endpoint, "9042")
	}
	return endpoint
}
