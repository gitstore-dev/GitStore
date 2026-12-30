// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gocql/gocql"
)

func openSession(cfg config.ScyllaConfig) (*gocql.Session, error) {
	cluster, err := scyllaCluster(cfg)
	if err != nil {
		return nil, err
	}
	session, err := cluster.CreateSession()
	if err != nil {
		return nil, fmt.Errorf("scylla: open session: %w", err)
	}
	return session, nil
}

func scyllaCluster(cfg config.ScyllaConfig) (*gocql.ClusterConfig, error) {
	endpoints, err := cfg.Endpoints()
	if err != nil {
		return nil, fmt.Errorf("scylla: %w", err)
	}
	cluster := gocql.NewCluster(endpoints.Hosts...)
	cluster.Port = endpoints.Port
	cluster.Keyspace = cfg.Keyspace
	cluster.Consistency = gocql.Quorum
	cluster.DisableShardAwarePort = cfg.DisableShardAwarePort
	if len(endpoints.Translations) != 0 {
		cluster.AddressTranslator = scyllaAddressTranslator(endpoints.Translations)
	}
	if cfg.Username != "" {
		cluster.Authenticator = gocql.PasswordAuthenticator{Username: cfg.Username, Password: cfg.Password}
	}
	if cfg.TLS {
		cluster.SslOpts = &gocql.SslOptions{EnableHostVerification: true}
	}
	return cluster, nil
}

type scyllaAddressTranslator map[netip.Addr]netip.AddrPort

func (t scyllaAddressTranslator) Translate(ip net.IP, port int) (net.IP, int) {
	return ip, port
}

func (t scyllaAddressTranslator) TranslateHost(host gocql.AddressTranslatorHostInfo, addr gocql.AddressPort) (gocql.AddressPort, error) {
	if host.HostID() == "" {
		return addr, nil // Initial contact points already carry their configured address and port.
	}
	ip, _ := netip.AddrFromSlice(addr.Address)
	target, ok := t[ip.Unmap()]
	if !ok {
		return addr, nil
	}
	port := addr.Port
	if int(port) == host.Port() {
		port = target.Port()
	}
	return gocql.AddressPort{Address: target.Addr().AsSlice(), Port: port}, nil
}
