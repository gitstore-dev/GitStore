// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package nodeid

import (
	"encoding/base64"
	"fmt"
)

// Encode produces the canonical GraphQL node identifier for a kind and UID.
func Encode(kind, uid string) string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("gid://GitStore/%s/%s", kind, uid)))
}
