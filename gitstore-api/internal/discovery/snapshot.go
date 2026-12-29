// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package discovery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

type document struct {
	SchemaVersion  string     `json:"schemaVersion"`
	ProfileID      string     `json:"profileId"`
	Endpoints      []Endpoint `json:"endpoints"`
	Authentication struct {
		Providers []Provider `json:"providers"`
	} `json:"authentication"`
	Extensions []Extension `json:"extensions"`
	Search     []Search    `json:"search"`
}

type snapshot struct {
	body    []byte
	etag    string
	maxAge  int
	origins map[string]bool
	enabled bool
	valid   bool
}

func buildSnapshot(c Config) (*snapshot, error) {
	s := &snapshot{enabled: c.Enabled, valid: true, origins: map[string]bool{}}
	if !c.Enabled {
		return s, nil
	}
	d, err := validateConfig(c)
	if err != nil {
		return nil, err
	}
	// Encode through maps so JSON object keys are ordered lexicographically.
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	var object map[string]any
	if err = json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(canonical)
	revision := "sha256:" + hex.EncodeToString(sum[:])
	object["revision"] = revision
	s.body, err = json.Marshal(object)
	if err != nil {
		return nil, err
	}
	if len(s.body) > 256*1024 {
		return nil, fmt.Errorf("discovery document exceeds 256 KiB")
	}
	s.etag = `"` + revision + `"`
	s.maxAge = c.MaxAge
	if s.maxAge == 0 {
		s.maxAge = 60
	}
	if s.maxAge < 0 || s.maxAge > 60 {
		return nil, fmt.Errorf("discovery max age must be in [1,60]")
	}
	for _, o := range c.AllowedOrigins {
		s.origins[o] = true
	}
	return s, nil
}
