// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package config

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// ScyllaEndpoints holds normalized seeds, the discovery fallback port and NAT mappings.
type ScyllaEndpoints struct {
	Hosts        []string
	Port         int
	Translations map[netip.Addr]netip.AddrPort
}

// Endpoints validates connection settings without resolving or dialing hosts.
func (c ScyllaConfig) Endpoints() (ScyllaEndpoints, error) {
	const defaultPort = 9042
	out := ScyllaEndpoints{Hosts: make([]string, len(c.Hosts)), Port: defaultPort}
	var commonPort int
	for i, endpoint := range c.Hosts {
		endpoint = strings.TrimSpace(endpoint)
		out.Hosts[i] = endpoint
		port := defaultPort
		if host, rawPort, err := net.SplitHostPort(endpoint); err == nil {
			port, err = strconv.Atoi(rawPort)
			if host == "" || err != nil || port < 1 || port > 65535 {
				return out, fmt.Errorf("invalid contact point %q", endpoint)
			}
		} else if _, ipErr := netip.ParseAddr(endpoint); endpoint == "" || (strings.ContainsAny(endpoint, ":[]") && ipErr != nil) {
			return out, fmt.Errorf("invalid contact point %q", endpoint)
		}
		if i == 0 {
			commonPort = port
		} else if commonPort != port {
			commonPort = 0
		}
	}
	// Some discovery tables do not carry a native port. Only a uniform seed
	// port can be used as their fallback; individual seed ports stay intact.
	if commonPort > 0 {
		out.Port = commonPort
	}
	out.Translations = make(map[netip.Addr]netip.AddrPort, len(c.AddressTranslations))
	for _, entry := range c.AddressTranslations {
		source, target, ok := strings.Cut(entry, "=")
		from, fromErr := netip.ParseAddr(strings.TrimSpace(source))
		to, toErr := netip.ParseAddrPort(strings.TrimSpace(target))
		if !ok || fromErr != nil || toErr != nil || from.Zone() != "" || to.Addr().Zone() != "" || to.Port() == 0 {
			return out, fmt.Errorf("invalid address translation %q; expected advertised-IP=reachable-IP:port", entry)
		}
		from = from.Unmap()
		if _, duplicate := out.Translations[from]; duplicate {
			return out, fmt.Errorf("duplicate address translation for %s", from)
		}
		out.Translations[from] = to
	}
	return out, nil
}
