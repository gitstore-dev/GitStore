// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate_test

import (
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestAdmissionReportCannotBeGitAuthored(t *testing.T) {
	for _, namespace := range []string{"namespace: demo\n", ""} {
		parser := validate.NewParser().WithRepositoryNamespace(func() (string, error) { return "demo", nil })
		parsed, _, err := parser.ParseResource(strings.NewReader("---\napiVersion: admission.gitstore.dev/v1beta1\nkind: AdmissionReport\nmetadata:\n  name: forged\n  " + namespace + "spec: {}\n---\nForged report"))
		require.Error(t, err)
		require.Nil(t, parsed)
	}
}
