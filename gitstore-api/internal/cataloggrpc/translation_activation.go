// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc

import (
	"fmt"

	"github.com/gitstore-dev/gitstore/translation"
)

// TranslationActivation carries the optional descriptor capability pin.
// Translation is always available; a configured pin must match this binary.
type TranslationActivation struct {
	DescriptorDigest string
}

func (activation TranslationActivation) Validate() error {
	if activation.DescriptorDigest != "" && activation.DescriptorDigest != translation.CapabilityDigest() {
		return fmt.Errorf("cataloggrpc: Translation descriptor capability mismatch")
	}
	return nil
}
