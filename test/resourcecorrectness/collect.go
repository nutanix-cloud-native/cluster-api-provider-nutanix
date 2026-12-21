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

package resourcecorrectness

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

// CollectBindings lists NutanixMachines in namespace and builds ownership bindings.
func CollectBindings(ctx context.Context, c client.Client, namespace string) ([]Binding, error) {
	list := &infrav1.NutanixMachineList{}
	if err := c.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing NutanixMachines: %w", err)
	}
	out := make([]Binding, 0, len(list.Items))
	for _, nm := range list.Items {
		out = append(out, Binding{
			MachineName:        nm.Name,
			NutanixMachineName: nm.Name,
			Namespace:          nm.Namespace,
			VMUUID:             nm.Status.VmUUID,
			ProviderID:         nm.Spec.ProviderID,
			Ready:              nm.Status.Ready,
		})
	}
	return out, nil
}
