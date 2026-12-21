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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

// CollectBindings lists NutanixMachines in namespace and builds ownership
// bindings. MachineName is the owning CAPI Machine name (CAPX names the Prism
// VM after the Machine), resolved via OwnerReferences or InfrastructureRef.
func CollectBindings(ctx context.Context, c client.Client, namespace string) ([]Binding, error) {
	list := &infrav1.NutanixMachineList{}
	if err := c.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing NutanixMachines: %w", err)
	}
	machines := &clusterv1.MachineList{}
	if err := c.List(ctx, machines, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing Machines: %w", err)
	}
	byInfra := map[string]string{}
	for _, m := range machines.Items {
		if m.Spec.InfrastructureRef.Name != "" {
			byInfra[m.Spec.InfrastructureRef.Name] = m.Name
		}
	}
	out := make([]Binding, 0, len(list.Items))
	for _, nm := range list.Items {
		machineName := ownerMachineName(nm.OwnerReferences)
		if machineName == "" {
			machineName = byInfra[nm.Name]
		}
		if machineName == "" {
			// Last resort for harnesses that create both with the same name.
			machineName = nm.Name
		}
		out = append(out, Binding{
			MachineName:        machineName,
			NutanixMachineName: nm.Name,
			Namespace:          nm.Namespace,
			VMUUID:             nm.Status.VmUUID,
			ProviderID:         nm.Spec.ProviderID,
			Ready:              nm.Status.Ready,
		})
	}
	return out, nil
}

func ownerMachineName(owners []metav1.OwnerReference) string {
	for _, or := range owners {
		if or.Kind == "Machine" && or.Name != "" {
			return or.Name
		}
	}
	return ""
}
