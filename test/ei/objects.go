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

package ei

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // NutanixClusterSpec.ControlPlaneEndpoint is still the v1beta1 type
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	credentials "github.com/nutanix-cloud-native/prism-go-client/environment/credentials"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

const (
	namespace = "sim-test"
	cluster   = "c1"
	simUser   = "admin"
	simPass   = "sim-secret"

	annFailureCount = "capx.nutanix.com/vm-create-failure-count"
	annRetryAfter   = "capx.nutanix.com/vm-create-retry-after"
)

// clusterName is the cluster machines are created in. The leak run walks ten
// names one after another; every other run leaves this as c1.
var clusterName = cluster

func clusterNow() string {
	if clusterName == "" {
		return cluster
	}
	return clusterName
}

func ensureCluster(ctx context.Context, c client.Client) error {
	name := clusterNow()
	objs := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name + "-pc-creds"},
			StringData: map[string]string{"credentials": fmt.Sprintf(
				`[{"type":"basic_auth","data":{"prismCentral":{"username":%q,"password":%q},"prismElements":null}}]`, simUser, simPass)},
		},
		&clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: clusterv1.ClusterSpec{
				ControlPlaneEndpoint: clusterv1.APIEndpoint{Host: "10.10.255.1", Port: 6443},
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: infrav1.GroupVersion.Group, Kind: "NutanixCluster", Name: name,
				},
			},
		},
		&infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: infrav1.NutanixClusterSpec{
				ControlPlaneEndpoint: capiv1beta1.APIEndpoint{Host: "10.10.255.1", Port: 6443},
				PrismCentral: &credentials.NutanixPrismEndpoint{
					Address:  "127.0.0.1",
					Port:     9440,
					Insecure: true,
					CredentialRef: &credentials.NutanixCredentialReference{
						Kind: credentials.SecretKind, Name: name + "-pc-creds", Namespace: namespace,
					},
				},
			},
		},
	}
	for _, obj := range objs {
		if err := c.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

func machineName(id string) string {
	return clusterNow() + "-" + strings.ToLower(id)
}

func createMachine(ctx context.Context, c client.Client, name string, tc Case) error {
	image, pe, subnet := "ubuntu-sim", "pe-sim", "subnet-sim"
	if tc.Image != "" {
		image = tc.Image
	}
	if tc.ClusterName != "" {
		pe = tc.ClusterName
	}
	if tc.Subnet != "" {
		subnet = tc.Subnet
	}
	nm := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: infrav1.NutanixMachineSpec{
			VCPUsPerSocket: 1,
			VCPUSockets:    2,
			MemorySize:     resource.MustParse("4Gi"),
			SystemDiskSize: resource.MustParse("40Gi"),
			BootType:       infrav1.NutanixBootTypeLegacy,
			Image:          &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To(image)},
			Cluster:        infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To(pe)},
			Subnets:        []infrav1.NutanixResourceIdentifier{{Type: infrav1.NutanixIdentifierName, Name: ptr.To(subnet)}},
		},
	}
	if tc.ExtraCategory {
		nm.Spec.AdditionalCategories = []infrav1.NutanixCategoryIdentifier{{Key: "Environment", Value: "ei"}}
	}
	if tc.MissingContainer {
		nm.Spec.DataDisks = []infrav1.NutanixMachineVMDisk{{
			DiskSize: resource.MustParse("10Gi"),
			StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
				DiskMode: infrav1.NutanixMachineDiskModeStandard,
				StorageContainer: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierName, Name: ptr.To("missing-container"),
				},
			},
		}}
	}
	objs := []client.Object{
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name + "-bootstrap"},
			StringData: map[string]string{"value": "#cloud-config\nhostname: " + name + "\n"},
		},
		nm,
		&clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace, Name: name,
				Labels: map[string]string{clusterv1.ClusterNameLabel: clusterNow()},
			},
			Spec: clusterv1.MachineSpec{
				ClusterName: clusterNow(),
				Version:     "v1.33.0",
				Bootstrap:   clusterv1.Bootstrap{DataSecretName: ptr.To(name + "-bootstrap")},
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: infrav1.GroupVersion.Group, Kind: "NutanixMachine", Name: name,
				},
			},
		},
	}
	for _, obj := range objs {
		if err := c.Create(ctx, obj); err != nil {
			return fmt.Errorf("creating %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

func deleteCluster(ctx context.Context, c client.Client) error {
	name := clusterNow()
	for _, obj := range []client.Object{
		&infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}},
		&clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name + "-pc-creds"}},
	} {
		if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		nc := &infrav1.NutanixCluster{}
		err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, nc)
		cl := &clusterv1.Cluster{}
		err2 := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cl)
		if apierrors.IsNotFound(err) && apierrors.IsNotFound(err2) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cluster %s was not deleted (nutanix=%v capi=%v)", name, err, err2)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func deleteMachine(ctx context.Context, c client.Client, name string) error {
	for _, obj := range []client.Object{
		&infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}},
		&clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name + "-bootstrap"}},
	} {
		if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}
