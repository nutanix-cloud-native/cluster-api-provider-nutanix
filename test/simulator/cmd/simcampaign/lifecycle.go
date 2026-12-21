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

package main

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // ControlPlaneEndpoint still v1beta1
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	credentials "github.com/nutanix-cloud-native/prism-go-client/environment/credentials"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/controllers"
)

const (
	ns       = "sim-test"
	clusterN = "c1"
)

func ensureNamespace(ctx context.Context, c client.Client) error {
	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	err := c.Create(ctx, nsObj)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

func createCluster(ctx context.Context, c client.Client, simPort int) error {
	if err := ensureNamespace(ctx, c); err != nil {
		return err
	}
	objs := []client.Object{
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: clusterN + "-pc-creds"},
			StringData: map[string]string{"credentials": fmt.Sprintf(
				`[{"type":"basic_auth","data":{"prismCentral":{"username":%q,"password":%q},"prismElements":null}}]`, simUser, simPass)},
		},
		&clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: clusterN},
			Spec: clusterv1.ClusterSpec{
				ControlPlaneEndpoint: clusterv1.APIEndpoint{Host: "10.10.255.1", Port: 6443},
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: infrav1.GroupVersion.Group, Kind: "NutanixCluster", Name: clusterN,
				},
			},
		},
		&infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: clusterN},
			Spec: infrav1.NutanixClusterSpec{
				ControlPlaneEndpoint: capiv1beta1.APIEndpoint{Host: "10.10.255.1", Port: 6443},
				PrismCentral: &credentials.NutanixPrismEndpoint{
					Address:  "127.0.0.1",
					Port:     int32(simPort),
					Insecure: true,
					CredentialRef: &credentials.NutanixCredentialReference{
						Kind: credentials.SecretKind, Name: clusterN + "-pc-creds", Namespace: ns,
					},
				},
			},
		},
	}
	for _, o := range objs {
		if err := c.Create(ctx, o); err != nil {
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			return fmt.Errorf("creating %T %s: %w", o, o.GetName(), err)
		}
	}
	return waitFor(ctx, "cluster infrastructure ready", func() (bool, string, error) {
		nc := &infrav1.NutanixCluster{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: clusterN}, nc); err != nil {
			return false, "", err
		}
		cl := &clusterv1.Cluster{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: clusterN}, cl); err != nil {
			return false, "", err
		}
		prov := cl.Status.Initialization.InfrastructureProvisioned != nil &&
			*cl.Status.Initialization.InfrastructureProvisioned
		return nc.Status.Ready && prov, fmt.Sprintf("ready=%v provisioned=%v", nc.Status.Ready, prov), nil
	})
}

func machineName(i int) string {
	return fmt.Sprintf("%s-md-0-%03d", clusterN, i)
}

func createMachines(ctx context.Context, c client.Client, n int) error {
	for i := 0; i < n; i++ {
		if err := createMachine(ctx, c, i); err != nil {
			return err
		}
	}
	return nil
}

func createMachine(ctx context.Context, c client.Client, i int) error {
	name := machineName(i)
	objs := []client.Object{
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + "-bootstrap"},
			StringData: map[string]string{"value": "## template: jinja\n#cloud-config\nhostname: {{ ds.meta_data.hostname }}\n"},
		},
		&infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: infrav1.NutanixMachineSpec{
				VCPUsPerSocket: 1,
				VCPUSockets:    2,
				MemorySize:     resource.MustParse("4Gi"),
				SystemDiskSize: resource.MustParse("40Gi"),
				BootType:       infrav1.NutanixBootTypeLegacy,
				Image:          &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("ubuntu-sim")},
				Cluster:        infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("pe-sim")},
				Subnets:        []infrav1.NutanixResourceIdentifier{{Type: infrav1.NutanixIdentifierName, Name: ptr.To("subnet-sim")}},
			},
		},
		&clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns, Name: name,
				Labels: map[string]string{clusterv1.ClusterNameLabel: clusterN},
			},
			Spec: clusterv1.MachineSpec{
				ClusterName: clusterN,
				Version:     "v1.33.0",
				Bootstrap:   clusterv1.Bootstrap{DataSecretName: ptr.To(name + "-bootstrap")},
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: infrav1.GroupVersion.Group, Kind: "NutanixMachine", Name: name,
				},
			},
		},
	}
	for _, o := range objs {
		if err := c.Create(ctx, o); err != nil {
			return fmt.Errorf("creating %T %s: %w", o, o.GetName(), err)
		}
	}
	return nil
}

func waitMachinesProvisioned(ctx context.Context, c client.Client, n int) error {
	return waitFor(ctx, fmt.Sprintf("%d machines provisioned", n), func() (bool, string, error) {
		ml := &clusterv1.MachineList{}
		if err := c.List(ctx, ml, client.InNamespace(ns)); err != nil {
			return false, "", err
		}
		nml := &infrav1.NutanixMachineList{}
		if err := c.List(ctx, nml, client.InNamespace(ns)); err != nil {
			return false, "", err
		}
		provisioned, ready := 0, 0
		for _, m := range ml.Items {
			if m.Status.Phase == string(clusterv1.MachinePhaseProvisioned) && m.Spec.ProviderID != "" {
				provisioned++
			}
		}
		for _, nm := range nml.Items {
			if nm.Status.Ready && nm.Status.VmUUID != "" {
				ready++
			}
		}
		return provisioned >= n && ready >= n,
			fmt.Sprintf("machinesProvisioned=%d nutanixReady=%d", provisioned, ready), nil
	})
}

func waitCreateTaskAnnotation(ctx context.Context, c client.Client, name string) (string, error) {
	var taskID string
	err := waitFor(ctx, "vm-creation-task-id", func() (bool, string, error) {
		nm := &infrav1.NutanixMachine{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, nm); err != nil {
			return false, "", err
		}
		taskID = nm.Annotations[controllers.VMCreationTaskIDAnnotation]
		return taskID != "", fmt.Sprintf("task=%q uuid=%q", taskID, nm.Status.VmUUID), nil
	})
	return taskID, err
}

func waitDeleteTaskAnnotation(ctx context.Context, c client.Client, name string) (string, error) {
	var taskID string
	err := waitFor(ctx, "vm-deletion-task-id", func() (bool, string, error) {
		nm := &infrav1.NutanixMachine{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, nm); err != nil {
			if apierrors.IsNotFound(err) {
				return true, "already gone", nil
			}
			return false, "", err
		}
		taskID = nm.Annotations[controllers.VMDeletionTaskIDAnnotation]
		return taskID != "", fmt.Sprintf("task=%q", taskID), nil
	})
	return taskID, err
}

func advanceCreateRetryAfter(ctx context.Context, c client.Client, name string) error {
	nm := &infrav1.NutanixMachine{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, nm); err != nil {
		return err
	}
	patch := client.MergeFrom(nm.DeepCopy())
	if nm.Annotations == nil {
		nm.Annotations = map[string]string{}
	}
	nm.Annotations[controllers.VMCreateRetryAfterAnnotation] = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	return c.Patch(ctx, nm, patch)
}

func waitMachineCreateErrorWithUUID(ctx context.Context, c client.Client, name string) error {
	return waitFor(ctx, "CreateError with vmUUID", func() (bool, string, error) {
		nm := &infrav1.NutanixMachine{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, nm); err != nil {
			return false, "", err
		}
		ok := nm.Status.FailureReason != nil && *nm.Status.FailureReason == "CreateError" && nm.Status.VmUUID != ""
		reason := ""
		if nm.Status.FailureReason != nil {
			reason = *nm.Status.FailureReason
		}
		return ok, fmt.Sprintf("failureReason=%s vmUUID=%s providerID=%s", reason, nm.Status.VmUUID, nm.Spec.ProviderID), nil
	})
}

func waitCreateFailureCount(ctx context.Context, c client.Client, name string, min int) error {
	return waitFor(ctx, fmt.Sprintf("create failure count >= %d", min), func() (bool, string, error) {
		nm := &infrav1.NutanixMachine{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, nm); err != nil {
			return false, "", err
		}
		raw := nm.Annotations[controllers.VMCreateFailureCountAnnotation]
		n, _ := strconv.Atoi(raw)
		return n >= min,
			fmt.Sprintf("count=%s retryAfter=%s", raw, nm.Annotations[controllers.VMCreateRetryAfterAnnotation]), nil
	})
}

func deleteCAPIMachine(ctx context.Context, c client.Client, name string) error {
	m := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	if err := c.Delete(ctx, m); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func deleteMachines(ctx context.Context, c client.Client) error {
	ml := &clusterv1.MachineList{}
	if err := c.List(ctx, ml, client.InNamespace(ns)); err != nil {
		return err
	}
	for i := range ml.Items {
		if err := c.Delete(ctx, &ml.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return waitFor(ctx, "machines gone", func() (bool, string, error) {
		ml := &clusterv1.MachineList{}
		if err := c.List(ctx, ml, client.InNamespace(ns)); err != nil {
			return false, "", err
		}
		nml := &infrav1.NutanixMachineList{}
		if err := c.List(ctx, nml, client.InNamespace(ns)); err != nil {
			return false, "", err
		}
		return len(ml.Items) == 0 && len(nml.Items) == 0,
			fmt.Sprintf("machines=%d nutanixMachines=%d", len(ml.Items), len(nml.Items)), nil
	})
}

func deleteCluster(ctx context.Context, c client.Client) error {
	cl := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: clusterN}}
	if err := c.Delete(ctx, cl); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	nc := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: clusterN}}
	_ = c.Delete(ctx, nc)
	return waitFor(ctx, "cluster gone", func() (bool, string, error) {
		err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: clusterN}, &clusterv1.Cluster{})
		nml := &infrav1.NutanixMachineList{}
		if lerr := c.List(ctx, nml, client.InNamespace(ns)); lerr != nil {
			return false, "", lerr
		}
		gone := apierrors.IsNotFound(err)
		return gone && len(nml.Items) == 0, fmt.Sprintf("clusterGone=%v nutanixMachines=%d", gone, len(nml.Items)), nil
	})
}

func cleanupIteration(ctx context.Context, c client.Client) error {
	var first error
	if err := deleteMachines(ctx, c); err != nil && first == nil {
		first = err
	}
	if err := deleteCluster(ctx, c); err != nil && first == nil {
		first = err
	}
	sl := &corev1.SecretList{}
	if err := c.List(ctx, sl, client.InNamespace(ns)); err == nil {
		for i := range sl.Items {
			_ = c.Delete(ctx, &sl.Items[i])
		}
	}
	return first
}

func waitFor(ctx context.Context, what string, check func() (bool, string, error)) error {
	last := ""
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	report := time.Now()
	for {
		ok, status, err := check()
		if err != nil {
			if time.Since(report) > 5*time.Second {
				fmt.Printf("  waiting for %s: error: %v\n", what, err)
				report = time.Now()
			}
		} else if ok {
			return nil
		} else if status != last || time.Since(report) > 5*time.Second {
			fmt.Printf("  waiting for %s: %s\n", what, status)
			last, report = status, time.Now()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for %s (last: %s)", what, last)
		case <-tick.C:
		}
	}
}
