//go:build e2e

/*
Copyright 2026 Nutanix

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkerOnlyMissingImageLeavesTheControlPlaneTemplate(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../templates/cluster-template.yaml")
	require.NoError(t, err)
	rendered := strings.ReplaceAll(string(raw), "${CLUSTER_NAME}", "prod")
	rendered = strings.ReplaceAll(rendered, "${NUTANIX_MACHINE_TEMPLATE_IMAGE_NAME:=placeholder-image}", "real-image")

	got, err := workerOnlyMissingImage(rendered, "prod", missingFailurePropagationImage)
	require.NoError(t, err)
	assert.Contains(t, got, "name: prod-mt-0")
	assert.Contains(t, got, "name: prod-mt-workers")
	assert.Contains(t, got, "name: "+missingFailurePropagationImage)
	assert.Contains(t, got, "name: real-image")
	assert.Equal(t, 1, strings.Count(got, "name: "+missingFailurePropagationImage))
}
