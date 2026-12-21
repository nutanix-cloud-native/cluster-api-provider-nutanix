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

package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/failurepropagation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // v1beta1 conditions carry severity
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestFailurePropagationAnnotationKeysMatchController(t *testing.T) {
	t.Parallel()
	assert.Equal(t, VMCreateFailureCountAnnotation, failurepropagation.VMCreateFailureCountAnnotation)
	assert.Equal(t, VMCreationTaskIDAnnotation, failurepropagation.VMCreationTaskIDAnnotation)
	assert.Equal(t, "infrastructure.cluster.x-k8s.io/nutanix-failure-records", failurepropagation.AnnotationKey)
}

func TestAnnotationReconcileDoesNotWriteMachineObjectsWhenNothingFailed(t *testing.T) {
	t.Parallel()
	nm := annotationMachine("worker-1", "uid-1")
	machine := annotationCAPIMachine("worker-1", "machine-uid")
	md := workerDeployment("prod-md-0", "md-uid")
	r := newAnnotationReconciler(t, nm, machine, md)
	beforeNM, beforeMachine, beforeMD := snapshotAnnotationInputs(t, r, nm, machine, md)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	assertAnnotationMachinesUntouched(t, r, beforeNM, beforeMachine)
	assertDeploymentUntouched(t, r, beforeMD)
	assert.Empty(t, annotationRecords(t, r, md))
}

func TestAnnotationReconcileWritesImageFailureOnMachineDeployment(t *testing.T) {
	t.Parallel()
	nm, machine, machineSet, md, cluster := workerGraph(
		"worker-1", "uid-1", `failed to get system disk image "missing-image": not found`,
	)
	nm.Spec.Image = &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("missing-image")}
	nm.Spec.Subnets = []infrav1.NutanixResourceIdentifier{{Type: infrav1.NutanixIdentifierName, Name: ptr.To("vlan0")}}
	r := newAnnotationReconciler(t, nm, machine, machineSet, md, cluster)
	beforeNM, beforeMachine, beforeMD := snapshotAnnotationInputs(t, r, nm, machine, md)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assertAnnotationMachinesUntouched(t, r, beforeNM, beforeMachine)
	gotMD := getDeployment(t, r, md)
	assert.Equal(t, beforeMD.Spec, gotMD.Spec)
	assert.Equal(t, beforeMD.Status, gotMD.Status)
	assert.Equal(t, "keep", gotMD.Annotations["unrelated"])

	records := annotationRecords(t, r, md)
	require.Len(t, records, 1)
	got := records[0]
	assert.Equal(t, "CreateError", got.Status.FailureReason)
	assert.Contains(t, got.Status.FailureMessage, "missing-image")
	assert.Equal(t, []string{failurepropagation.FailureResourceImage}, got.Status.FailedResources)
	assert.Contains(t, got.Status.InvolvedResources, failurepropagation.FailureResourceSubnet)
	require.NotNil(t, got.Status.ResourceContext.Image)
	assert.Equal(t, "missing-image", got.Status.ResourceContext.Image.Name)
	assert.Equal(t, "prod", got.Spec.ClusterName)
	require.NotNil(t, got.Spec.MachineRef)
	assert.Equal(t, types.UID("machine-uid"), got.Spec.MachineRef.UID)
	require.NotNil(t, got.Spec.MachineSetRef)
	assert.Equal(t, "prod-md-0-abc", got.Spec.MachineSetRef.Name)
	require.NotNil(t, got.Spec.MachineDeploymentRef)
	assert.Equal(t, types.UID("md-uid"), got.Spec.MachineDeploymentRef.UID)
	assert.Equal(t, int32(1), got.Status.ObservationCount)
	assert.Empty(t, annotationRecords(t, r, cluster))

	rv := gotMD.ResourceVersion
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	againMD := getDeployment(t, r, md)
	assert.Equal(t, rv, againMD.ResourceVersion, "an unchanged failure must not patch the parent")
	assert.Equal(t, int32(1), annotationRecords(t, r, md)[0].Status.ObservationCount)

	nm.Status.FailureMessage = ptr.To(`failed to get system disk image "other-image": not found`)
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	updated := annotationRecords(t, r, md)[0]
	assert.Equal(t, int32(2), updated.Status.ObservationCount)
	assert.Equal(t, got.Status.FirstObservedTime, updated.Status.FirstObservedTime)
	assert.Contains(t, updated.Status.FailureMessage, "other-image")
}

func TestAnnotationReconcileKeepsConditionFailureBeforeFailureReasonIsSet(t *testing.T) {
	t.Parallel()
	nm := annotationMachine("worker-1", "uid-1")
	nm.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: "prod-md-0"}
	nm.Status.Conditions = []capiv1beta1.Condition{{
		Type:     infrav1.VMProvisionedCondition,
		Status:   corev1.ConditionFalse,
		Severity: capiv1beta1.ConditionSeverityError,
		Reason:   infrav1.VMProvisionedTaskFailed,
		Message:  "Prism VM create failed (attempt 1/4); will retry after 30m0s: not enough cores",
	}}
	md := workerDeployment("prod-md-0", "md-uid")
	r := newAnnotationReconciler(t, nm, md)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	got := annotationRecords(t, r, md)[0]
	assert.Empty(t, got.Status.MachineFailureReason)
	assert.Equal(t, failurepropagation.FailureSourceCondition, got.Status.FailureReasonSource)
	assert.Contains(t, got.Status.FailureMessage, "not enough cores")
	assert.Contains(t, got.Status.FailedResources, failurepropagation.FailureResourceVM)
}

func TestAnnotationReconcileControlPlaneClusterAndMissingParent(t *testing.T) {
	t.Parallel()

	t.Run("control plane", func(t *testing.T) {
		t.Parallel()
		nm := failingAnnotationMachine("cp-1", "uid-cp", "failed to create VM cp-1: task failed")
		nm.Labels = map[string]string{
			capiv1beta2.ClusterNameLabel:             "prod",
			capiv1beta2.MachineControlPlaneNameLabel: "prod-cp",
		}
		nm.OwnerReferences = []metav1.OwnerReference{{Kind: "Machine", Name: "cp-1", UID: "machine-uid"}}
		machine := annotationCAPIMachine("cp-1", "machine-uid")
		machine.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "controlplane.cluster.x-k8s.io/v1beta2",
			Kind:       "KubeadmControlPlane",
			Name:       "prod-cp",
			UID:        "kcp-uid",
		}}
		kcp := kubeadmControlPlane("prod-cp", "kcp-uid")
		cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
		r := newAnnotationReconciler(t, nm, machine, kcp, cluster)

		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		records := annotationRecords(t, r, kcp)
		require.Len(t, records, 1)
		assert.Nil(t, records[0].Spec.MachineDeploymentRef)
		require.NotNil(t, records[0].Spec.ControlPlaneRef)
		assert.Equal(t, "KubeadmControlPlane", records[0].Spec.ControlPlaneRef.Kind)
		assert.Equal(t, types.UID("kcp-uid"), records[0].Spec.ControlPlaneRef.UID)
		assert.Empty(t, annotationRecords(t, r, cluster))
	})

	t.Run("cluster fallback", func(t *testing.T) {
		t.Parallel()
		nm := failingAnnotationMachine("alone", "uid-alone", "at least one subnet is needed to create the VM alone")
		nm.Labels = map[string]string{capiv1beta2.ClusterNameLabel: "prod"}
		cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
		r := newAnnotationReconciler(t, nm, cluster)

		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		records := annotationRecords(t, r, cluster)
		require.Len(t, records, 1)
		assert.Equal(t, "prod", records[0].Spec.ClusterName)
		assert.Nil(t, records[0].Spec.MachineDeploymentRef)
		assert.Contains(t, records[0].Status.FailedResources, failurepropagation.FailureResourceSubnet)
	})

	t.Run("deployment missing falls back to cluster", func(t *testing.T) {
		t.Parallel()
		nm := failingAnnotationMachine("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
		nm.Labels = map[string]string{
			capiv1beta2.ClusterNameLabel:           "prod",
			capiv1beta2.MachineDeploymentNameLabel: "prod-md-0",
		}
		cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
		r := newAnnotationReconciler(t, nm, cluster)

		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		records := annotationRecords(t, r, cluster)
		require.Len(t, records, 1)
		assert.Contains(t, records[0].Status.FailureMessage, "missing-image")
	})

	t.Run("deployment appears and removes the cluster copy", func(t *testing.T) {
		t.Parallel()
		nm, _, _, md, cluster := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
		r := newAnnotationReconciler(t, nm, cluster)

		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		require.Len(t, annotationRecords(t, r, cluster), 1)

		require.NoError(t, r.Create(context.Background(), md))
		_, err = r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		require.Len(t, annotationRecords(t, r, md), 1)
		assert.Empty(t, annotationRecords(t, r, cluster))
	})

	t.Run("cluster copy stays when the deployment cannot store the record", func(t *testing.T) {
		t.Parallel()
		nm, _, _, md, cluster := workerGraph("worker-1", "uid-1", strings.Repeat("e", failurepropagation.MaxFailureMessageLength))
		r := newAnnotationReconciler(t, nm, cluster)
		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		require.Len(t, annotationRecords(t, r, cluster), 1)

		md.Annotations["unrelated"] = strings.Repeat("a", 250*1024)
		require.NoError(t, r.Create(context.Background(), md))
		_, err = r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		assert.Empty(t, annotationRecords(t, r, md))
		require.Len(t, annotationRecords(t, r, cluster), 1)
		assert.Equal(t, types.UID("uid-1"), annotationRecords(t, r, cluster)[0].Spec.NutanixMachineRef.UID)
	})

	t.Run("restart sweep marks a cluster copy deleted", func(t *testing.T) {
		t.Parallel()
		sibling := failingAnnotationMachine("sibling", "uid-sibling", "failed to create VM sibling: task failed")
		sibling.Labels = map[string]string{
			capiv1beta2.ClusterNameLabel:           "prod",
			capiv1beta2.MachineDeploymentNameLabel: "prod-md-0",
		}
		md := workerDeployment("prod-md-0", "md-uid")
		cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{
			Name: "prod", Namespace: "ns", UID: "cluster-uid",
			Annotations: map[string]string{
				failurepropagation.AnnotationKey: mustAnnotationDocument(t, failurepropagation.FailureRecord{
					Spec: failurepropagation.NutanixMachineFailureSpec{
						ClusterName:       "prod",
						NutanixMachineRef: failurepropagation.FailureObjectRef{Name: "gone", UID: "uid-gone"},
					},
					Status: failurepropagation.NutanixMachineFailureStatus{
						FailureReason:  "CreateError",
						FailureMessage: "image missing",
					},
				}),
			},
		}}
		// A new reconciler has no tombstone. The deleted machine is not in the client.
		r := newAnnotationReconciler(t, sibling, md, cluster)

		_, err := r.Reconcile(context.Background(), requestFor(sibling))
		require.NoError(t, err)
		var gone failurepropagation.FailureRecord
		for _, record := range annotationRecords(t, r, cluster) {
			if record.Spec.NutanixMachineRef.UID == "uid-gone" {
				gone = record
			}
		}
		require.Equal(t, types.UID("uid-gone"), gone.Spec.NutanixMachineRef.UID)
		assert.True(t, gone.Status.MachineDeleted)
		assert.True(t, gone.Status.FailurePresentAtDeletion)
	})

	t.Run("missing kubeadm control plane api falls back to cluster", func(t *testing.T) {
		t.Parallel()
		nm := failingAnnotationMachine("cp-1", "uid-cp", "failed to create VM cp-1: task failed")
		nm.Labels = map[string]string{
			capiv1beta2.ClusterNameLabel:             "prod",
			capiv1beta2.MachineControlPlaneNameLabel: "prod-cp",
		}
		cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
		r := newAnnotationReconciler(t, nm, cluster)
		r.Client = kcpMissingClient{Client: r.Client}

		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		records := annotationRecords(t, r, cluster)
		require.Len(t, records, 1)
		assert.Equal(t, types.UID("uid-cp"), records[0].Spec.NutanixMachineRef.UID)
	})

	t.Run("cluster missing", func(t *testing.T) {
		t.Parallel()
		nm := failingAnnotationMachine("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
		nm.Labels = map[string]string{capiv1beta2.ClusterNameLabel: "prod"}
		r := newAnnotationReconciler(t, nm)

		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not available yet")
	})
}

func TestAnnotationReconcileBoundsTheAnnotationBySize(t *testing.T) {
	t.Parallel()
	md := workerDeployment("prod-md-0", "md-uid")
	cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
	message := strings.Repeat("e", failurepropagation.MaxFailureMessageLength)
	objs := []client.Object{md, cluster}
	var names []string
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("worker-%02d", i)
		names = append(names, name)
		nm := failingAnnotationMachine(name, "uid-"+name, message)
		nm.Labels = map[string]string{
			capiv1beta2.ClusterNameLabel:           "prod",
			capiv1beta2.MachineDeploymentNameLabel: "prod-md-0",
		}
		objs = append(objs, nm)
	}
	r := newAnnotationReconciler(t, objs...)
	for _, name := range names {
		_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: name}})
		require.NoError(t, err)
	}
	current := md.DeepCopy()
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(md), current))
	raw := current.Annotations[failurepropagation.AnnotationKey]
	assert.LessOrEqual(t, len(raw), failurepropagation.MaxAnnotationBytes)
	records := annotationRecords(t, r, md)
	assert.Less(t, len(records), 40)
	assert.Equal(t, types.UID("uid-"+names[len(names)-1]), records[len(records)-1].Spec.NutanixMachineRef.UID)
}

func TestAnnotationReconcileDropsTheRecordWhenOtherAnnotationsFillTheBudget(t *testing.T) {
	t.Parallel()
	md := workerDeployment("prod-md-0", "md-uid")
	md.Annotations["unrelated"] = strings.Repeat("a", 250*1024)
	cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
	nm := failingAnnotationMachine("worker-1", "uid-1", strings.Repeat("e", failurepropagation.MaxFailureMessageLength))
	nm.Labels = map[string]string{
		capiv1beta2.ClusterNameLabel:           "prod",
		capiv1beta2.MachineDeploymentNameLabel: "prod-md-0",
	}
	r := newAnnotationReconciler(t, nm, md, cluster)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	current := md.DeepCopy()
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(md), current))
	assert.Equal(t, md.Annotations["unrelated"], current.Annotations["unrelated"])
	assert.Empty(t, annotationRecords(t, r, md))
}

func TestAnnotationReconcileKeepsAStoredRecordThatNoLongerFits(t *testing.T) {
	t.Parallel()
	message := strings.Repeat("e", failurepropagation.MaxFailureMessageLength)
	md := workerDeployment("prod-md-0", "md-uid")
	md.Annotations["unrelated"] = strings.Repeat("a", 250*1024)
	md.Annotations[failurepropagation.AnnotationKey] = mustAnnotationDocument(t, failurepropagation.FailureRecord{
		Spec: failurepropagation.NutanixMachineFailureSpec{
			NutanixMachineRef: failurepropagation.FailureObjectRef{Name: "worker-1", UID: "uid-1"},
		},
		Status: failurepropagation.NutanixMachineFailureStatus{
			FailureReason:  "CreateError",
			FailureMessage: message,
		},
	})
	cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
	nm := failingAnnotationMachine("worker-1", "uid-1", message)
	nm.Labels = map[string]string{
		capiv1beta2.ClusterNameLabel:           "prod",
		capiv1beta2.MachineDeploymentNameLabel: "prod-md-0",
	}
	r := newAnnotationReconciler(t, nm, md, cluster)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	records := annotationRecords(t, r, md)
	require.Len(t, records, 1)
	assert.Equal(t, types.UID("uid-1"), records[0].Spec.NutanixMachineRef.UID)
	assert.Equal(t, message, records[0].Status.FailureMessage)
}

func TestAnnotationReconcileDropsTombstoneWhenClusterIsGone(t *testing.T) {
	t.Parallel()
	nm := failingAnnotationMachine("worker-1", "uid-1", "failed to create VM worker-1: task failed")
	nm.Labels = map[string]string{capiv1beta2.ClusterNameLabel: "prod"}
	r := newAnnotationReconciler(t, nm)
	require.NoError(t, r.Delete(context.Background(), nm))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, &annotationRecordingQueue{})

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assert.Empty(t, r.tombstones.pending(client.ObjectKeyFromObject(nm)))

	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
}

func TestAnnotationReconcileRecoveryMarksClusterFallback(t *testing.T) {
	t.Parallel()
	md := workerDeployment("prod-md-0", "md-uid")
	cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{
		Name: "prod", Namespace: "ns", UID: "cluster-uid",
		Annotations: map[string]string{
			failurepropagation.AnnotationKey: mustAnnotationDocument(t, failurepropagation.FailureRecord{
				Spec: failurepropagation.NutanixMachineFailureSpec{
					NutanixMachineRef: failurepropagation.FailureObjectRef{Name: "worker-1", UID: "uid-1"},
				},
				Status: failurepropagation.NutanixMachineFailureStatus{
					FailureReason:  "CreateError",
					FailureMessage: "failed to create VM worker-1: task failed",
				},
			}),
		},
	}}
	nm := annotationMachine("worker-1", "uid-1")
	nm.Labels = map[string]string{
		capiv1beta2.ClusterNameLabel:           "prod",
		capiv1beta2.MachineDeploymentNameLabel: md.Name,
	}
	r := newAnnotationReconciler(t, nm, md, cluster)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	records := annotationRecords(t, r, cluster)
	require.Len(t, records, 1)
	assert.True(t, records[0].Status.Recovered)
	assert.NotNil(t, records[0].Status.RecoveredTime)
	assert.Empty(t, annotationRecords(t, r, md))
}

func TestAnnotationSweepDoesNotMarkAMachineTheCacheListMissed(t *testing.T) {
	t.Parallel()
	md := workerDeployment("prod-md-0", "md-uid")
	md.Annotations[failurepropagation.AnnotationKey] = mustAnnotationDocument(t, failurepropagation.FailureRecord{
		Spec: failurepropagation.NutanixMachineFailureSpec{
			NutanixMachineRef: failurepropagation.FailureObjectRef{Name: "worker-1", UID: "uid-1"},
		},
		Status: failurepropagation.NutanixMachineFailureStatus{
			FailureReason:  "CreateError",
			FailureMessage: "failed to create VM worker-1: task failed",
		},
	})
	live := failingAnnotationMachine("worker-1", "uid-1", "failed to create VM worker-1: task failed")
	r := newAnnotationReconciler(t, md)
	reader := newAnnotationReconciler(t, live)
	r.APIReader = reader.Client

	require.NoError(t, r.markAbsentOnParent(context.Background(), md, map[types.UID]struct{}{}))
	records := annotationRecords(t, r, md)
	require.Len(t, records, 1)
	assert.False(t, records[0].Status.MachineDeleted)
}

func TestAnnotationReconcileRemovesClusterCopyWhenTheListLags(t *testing.T) {
	t.Parallel()
	nm, _, _, md, cluster := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	cluster.Annotations = map[string]string{
		failurepropagation.AnnotationKey: mustAnnotationDocument(t, failurepropagation.FailureRecord{
			Spec: failurepropagation.NutanixMachineFailureSpec{
				NutanixMachineRef: failurepropagation.FailureObjectRef{Name: "worker-1", UID: "uid-1"},
			},
			Status: failurepropagation.NutanixMachineFailureStatus{
				FailureReason:  "CreateError",
				FailureMessage: `failed to get system disk image "missing-image": not found`,
			},
		}),
	}
	r := newAnnotationReconciler(t, nm, md, cluster)
	direct := r.Client
	r.APIReader = direct
	r.Client = staleParentClient{Client: direct}

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	r.Client = direct
	require.Len(t, annotationRecords(t, r, md), 1)
	assert.Empty(t, annotationRecords(t, r, cluster))
}

// staleParentClient serves list and get copies without the failure annotation.
// The direct reader still returns what was stored.
type staleParentClient struct {
	client.Client
}

func (c staleParentClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	annotations := obj.GetAnnotations()
	delete(annotations, failurepropagation.AnnotationKey)
	obj.SetAnnotations(annotations)
	return nil
}

func (c staleParentClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	clusters, ok := list.(*capiv1beta2.ClusterList)
	if !ok {
		return nil
	}
	for i := range clusters.Items {
		annotations := clusters.Items[i].GetAnnotations()
		delete(annotations, failurepropagation.AnnotationKey)
		clusters.Items[i].SetAnnotations(annotations)
	}
	return nil
}

func TestAnnotationReconcileRequeuesWhenParentCannotBeResolved(t *testing.T) {
	t.Parallel()
	nm := failingAnnotationMachine("worker-1", "uid-1", "failed to create VM worker-1: task failed")
	r := newAnnotationReconciler(t, nm)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no durable parent")
}

func TestAnnotationReconcileRecoveryAndLaterFailure(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	r := newAnnotationReconciler(t, nm, md)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	nm.Status.FailureReason = nil
	nm.Status.FailureMessage = nil
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	recovered := annotationRecords(t, r, md)[0]
	assert.True(t, recovered.Status.Recovered)
	assert.Contains(t, recovered.Status.FailureMessage, "missing-image")
	assert.NotNil(t, recovered.Status.RecoveredTime)

	nm.Status.FailureReason = ptr.To("PowerOnError")
	nm.Status.FailureMessage = ptr.To("failed to create VM worker-1: powering on")
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	again := annotationRecords(t, r, md)[0]
	assert.False(t, again.Status.Recovered)
	assert.Nil(t, again.Status.RecoveredTime)
	assert.Equal(t, "PowerOnError", again.Status.FailureReason)
	assert.Contains(t, again.Status.FailedResources, failurepropagation.FailureResourceVM)
}

func TestAnnotationReconcileMachineDeletionKeepsTheRecord(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	r := newAnnotationReconciler(t, nm, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	require.NoError(t, r.Delete(context.Background(), nm))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, &annotationRecordingQueue{})
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	got := annotationRecords(t, r, md)[0]
	assert.True(t, got.Status.MachineDeleted)
	assert.True(t, got.Status.FailurePresentAtDeletion)
	assert.Contains(t, got.Status.FailureMessage, "missing-image")
	assert.NotNil(t, got.Status.MachineDeletedTime)
}

func TestAnnotationReconcileDeletionTimestampWhileObjectRemains(t *testing.T) {
	t.Parallel()
	nm, machine, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	now := metav1.Now()
	nm.DeletionTimestamp = &now
	nm.Finalizers = []string{"keep-for-test"}
	r := newAnnotationReconciler(t, nm, machine, md)
	beforeNM, beforeMachine, _ := snapshotAnnotationInputs(t, r, nm, machine, md)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assertAnnotationMachinesUntouched(t, r, beforeNM, beforeMachine)
	got := annotationRecords(t, r, md)[0]
	assert.True(t, got.Status.MachineDeleted)
	assert.True(t, got.Status.FailurePresentAtDeletion)
}

func TestAnnotationReconcileTombstoneCapturesInFlightCreate(t *testing.T) {
	t.Parallel()
	nm := annotationMachine("worker-1", "uid-1")
	nm.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: "prod-md-0"}
	nm.Annotations = map[string]string{VMCreationTaskIDAnnotation: "task-123"}
	md := workerDeployment("prod-md-0", "md-uid")
	r := newAnnotationReconciler(t, nm, md)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assert.Empty(t, annotationRecords(t, r, md), "an in-flight create is not a failure yet")

	require.NoError(t, r.Delete(context.Background(), nm))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, &annotationRecordingQueue{})
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	got := annotationRecords(t, r, md)[0]
	assert.Equal(t, "RemovedDuringVMCreate", got.Status.FailureReason)
	assert.Contains(t, got.Status.FailureMessage, "task-123")
	assert.Equal(t, "task-123", got.Status.ResourceContext.VMCreateTaskID)
	assert.True(t, got.Status.MachineDeleted)
	assert.True(t, got.Status.FailurePresentAtDeletion)
}

func TestAnnotationReconcileDeleteEventStoresTombstone(t *testing.T) {
	t.Parallel()
	nm := failingAnnotationMachine("worker-1", "uid-1", "failed to create VM worker-1: task failed")
	q := &annotationRecordingQueue{}
	r := newAnnotationReconciler(t)
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, q)
	require.Len(t, q.items, 1)
	assert.Equal(t, requestFor(nm), q.items[0])
	pending := r.tombstones.pending(requestFor(nm).NamespacedName)
	require.Len(t, pending, 1)
	assert.Equal(t, nm.UID, pending[0].UID)
}

func TestAnnotationReconcileKeepsTombstoneWhenParentPatchFails(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	r := newAnnotationReconciler(t, nm, md)
	require.NoError(t, r.Delete(context.Background(), nm))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, &annotationRecordingQueue{})
	r.Client = &failPatchClient{Client: r.Client, remaining: 1, err: fmt.Errorf("injected patch failure")}

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "injected patch failure")
	pending := r.tombstones.pending(requestFor(nm).NamespacedName)
	require.Len(t, pending, 1)
	assert.Equal(t, nm.UID, pending[0].UID)
	assert.Empty(t, annotationRecords(t, r, md))

	inner, ok := r.Client.(*failPatchClient)
	require.True(t, ok)
	r.Client = inner.Client
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assert.Empty(t, r.tombstones.pending(requestFor(nm).NamespacedName))
	got := annotationRecords(t, r, md)[0]
	assert.True(t, got.Status.MachineDeleted)
	assert.Contains(t, got.Status.FailureMessage, "missing-image")
}

func TestAnnotationReconcileHealthyReplacementProcessesOldTombstone(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "old": not found`)
	r := newAnnotationReconciler(t, nm, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), nm))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, &annotationRecordingQueue{})

	replacement := annotationMachine("worker-1", "uid-2")
	replacement.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
	replacement.Status.Ready = true
	require.NoError(t, r.Create(context.Background(), replacement))
	_, err = r.Reconcile(context.Background(), requestFor(replacement))
	require.NoError(t, err)

	records := annotationRecords(t, r, md)
	require.Len(t, records, 1)
	assert.Equal(t, types.UID("uid-1"), records[0].Spec.NutanixMachineRef.UID)
	assert.True(t, records[0].Status.MachineDeleted)
	assert.True(t, records[0].Status.FailurePresentAtDeletion)
	assert.Contains(t, records[0].Status.FailureMessage, "old")
	assert.Empty(t, r.tombstones.pending(requestFor(nm).NamespacedName))
}

func TestAnnotationReconcileSparseTombstoneWithHealthyReplacement(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "old": not found`)
	r := newAnnotationReconciler(t, nm, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), nm))

	stub := &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: nm.Name, Namespace: nm.Namespace}}
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{
		Object:             stub,
		DeleteStateUnknown: true,
	}, &annotationRecordingQueue{})

	replacement := annotationMachine("worker-1", "uid-2")
	replacement.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
	replacement.Status.Ready = true
	require.NoError(t, r.Create(context.Background(), replacement))
	_, err = r.Reconcile(context.Background(), requestFor(replacement))
	require.NoError(t, err)

	records := annotationRecords(t, r, md)
	require.Len(t, records, 1)
	assert.Equal(t, types.UID("uid-1"), records[0].Spec.NutanixMachineRef.UID)
	assert.True(t, records[0].Status.MachineDeleted)
	assert.True(t, records[0].Status.FailurePresentAtDeletion)
	assert.False(t, records[0].Status.Recovered)
	assert.Empty(t, r.tombstones.pending(requestFor(nm).NamespacedName))
}

func TestAnnotationReconcileLateTombstoneDoesNotMarkTheLiveUIDDeleted(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "old": not found`)
	r := newAnnotationReconciler(t, nm, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), nm))

	replacement := failingAnnotationMachine("worker-1", "uid-2", `failed to get system disk image "new": not found`)
	replacement.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
	require.NoError(t, r.Create(context.Background(), replacement))
	_, err = r.Reconcile(context.Background(), requestFor(replacement))
	require.NoError(t, err)

	// The delete event arrives after the replacement record has been written.
	r.tombstones.store(nm)
	_, err = r.Reconcile(context.Background(), requestFor(replacement))
	require.NoError(t, err)

	records := annotationRecords(t, r, md)
	require.Len(t, records, 2)
	for _, record := range records {
		switch record.Spec.NutanixMachineRef.UID {
		case "uid-1":
			assert.True(t, record.Status.MachineDeleted)
			assert.True(t, record.Status.FailurePresentAtDeletion)
		case "uid-2":
			assert.False(t, record.Status.MachineDeleted)
			assert.False(t, record.Status.FailurePresentAtDeletion)
			assert.Contains(t, record.Status.FailureMessage, "new")
		default:
			t.Fatalf("unexpected uid %s", record.Spec.NutanixMachineRef.UID)
		}
	}
}

func TestAnnotationReconcileLiveObservationClearsStaleMachineDeleted(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "old": not found`)
	r := newAnnotationReconciler(t, nm, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	records := annotationRecords(t, r, md)
	require.Len(t, records, 1)
	records[0].Status.MachineDeleted = true
	records[0].Status.FailurePresentAtDeletion = true
	raw, err := json.Marshal(failurepropagation.FailureDocument{Records: records})
	require.NoError(t, err)
	current := getDeployment(t, r, md)
	current.Annotations[failurepropagation.AnnotationKey] = string(raw)
	require.NoError(t, r.Update(context.Background(), current))

	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	got := annotationRecords(t, r, md)[0]
	assert.False(t, got.Status.MachineDeleted)
	assert.False(t, got.Status.FailurePresentAtDeletion)
	assert.Nil(t, got.Status.MachineDeletedTime)
}

func TestAnnotationReconcileSweepMarksUIDGoneAfterRestart(t *testing.T) {
	t.Parallel()
	first, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "old": not found`)
	second := failingAnnotationMachine("worker-2", "uid-2", `failed to get system disk image "new": not found`)
	second.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
	r := newAnnotationReconciler(t, first, second, md)
	_, err := r.Reconcile(context.Background(), requestFor(first))
	require.NoError(t, err)
	_, err = r.Reconcile(context.Background(), requestFor(second))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), first))

	_, err = r.Reconcile(context.Background(), requestFor(second))
	require.NoError(t, err)
	records := annotationRecords(t, r, md)
	require.Len(t, records, 2)
	for _, record := range records {
		if record.Spec.NutanixMachineRef.UID == "uid-1" {
			assert.True(t, record.Status.MachineDeleted)
			assert.True(t, record.Status.FailurePresentAtDeletion)
		}
		if record.Spec.NutanixMachineRef.UID == "uid-2" {
			assert.False(t, record.Status.MachineDeleted)
		}
	}
}

func TestAnnotationReconcileSparseTombstoneMarksClusterCopy(t *testing.T) {
	t.Parallel()
	nm := failingAnnotationMachine("worker-1", "uid-1", `failed to get system disk image "old": not found`)
	nm.Labels = map[string]string{
		capiv1beta2.ClusterNameLabel:           "prod",
		capiv1beta2.MachineDeploymentNameLabel: "failprop-md",
	}
	cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
	r := newAnnotationReconciler(t, nm, cluster)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.Len(t, annotationRecords(t, r, cluster), 1)
	require.NoError(t, r.Delete(context.Background(), nm))

	md := workerDeployment("failprop-md", "md-uid")
	require.NoError(t, r.Create(context.Background(), md))
	replacement := annotationMachine("worker-1", "uid-2")
	replacement.Labels = map[string]string{
		capiv1beta2.ClusterNameLabel:           "prod",
		capiv1beta2.MachineDeploymentNameLabel: md.Name,
	}
	replacement.Status.Ready = true
	require.NoError(t, r.Create(context.Background(), replacement))
	r.tombstones.store(&infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: nm.Name, Namespace: nm.Namespace}})

	_, err = r.Reconcile(context.Background(), requestFor(replacement))
	require.NoError(t, err)
	got := annotationRecords(t, r, cluster)
	require.Len(t, got, 1)
	assert.Equal(t, types.UID("uid-1"), got[0].Spec.NutanixMachineRef.UID)
	assert.True(t, got[0].Status.MachineDeleted)
	assert.Empty(t, annotationRecords(t, r, md))
}

func TestAnnotationReconcilePatchCarriesResourceVersion(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "old": not found`)
	r := newAnnotationReconciler(t, nm, md)
	capture := &capturePatchClient{Client: r.Client}
	r.Client = capture
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assert.Contains(t, string(capture.data), `"resourceVersion"`)
}

func TestAnnotationReconcileDeleteStateUnknownMarksExistingRecord(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	r := newAnnotationReconciler(t, nm, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), nm))

	stub := &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: nm.Name, Namespace: nm.Namespace}}
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{
		Object:             stub,
		DeleteStateUnknown: true,
	}, &annotationRecordingQueue{})
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	got := annotationRecords(t, r, md)[0]
	assert.True(t, got.Status.MachineDeleted)
	assert.True(t, got.Status.FailurePresentAtDeletion)
	assert.Contains(t, got.Status.FailureMessage, "missing-image")
	assert.Empty(t, r.tombstones.pending(requestFor(nm).NamespacedName))
}

func TestAnnotationReconcileDeletedFallsBackToClusterWhenDeploymentGone(t *testing.T) {
	t.Parallel()
	nm, _, _, md, cluster := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	r := newAnnotationReconciler(t, nm, md, cluster)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), md))
	require.NoError(t, r.Delete(context.Background(), nm))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, &annotationRecordingQueue{})

	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	records := annotationRecords(t, r, cluster)
	require.Len(t, records, 1)
	assert.True(t, records[0].Status.MachineDeleted)
	assert.Contains(t, records[0].Status.FailureMessage, "missing-image")
}

func TestAnnotationReconcileHealthyDeleteDoesNotWrite(t *testing.T) {
	t.Parallel()
	nm := annotationMachine("worker-1", "uid-1")
	nm.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: "prod-md-0"}
	nm.Status.Ready = true
	md := workerDeployment("prod-md-0", "md-uid")
	r := newAnnotationReconciler(t, nm, md)
	require.NoError(t, r.Delete(context.Background(), nm))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, &annotationRecordingQueue{})

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assert.Empty(t, getDeployment(t, r, md).Annotations[failurepropagation.AnnotationKey])
}

func TestAnnotationReconcileRecoveredThenDeletedDoesNotClaimFailureAtDeletion(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	r := newAnnotationReconciler(t, nm, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	nm.Status.FailureReason = nil
	nm.Status.FailureMessage = nil
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	stored := &infrav1.NutanixMachine{}
	require.NoError(t, r.Get(context.Background(), requestFor(nm).NamespacedName, stored))
	require.NoError(t, r.Delete(context.Background(), stored))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: stored}, &annotationRecordingQueue{})
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	got := annotationRecords(t, r, md)[0]
	assert.True(t, got.Status.Recovered)
	assert.True(t, got.Status.MachineDeleted)
	assert.False(t, got.Status.FailurePresentAtDeletion)
	assert.Contains(t, got.Status.FailureMessage, "missing-image")
}

func TestAnnotationReconcileTwoMachinesDoNotClobber(t *testing.T) {
	t.Parallel()
	first, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "one": not found`)
	second := failingAnnotationMachine("worker-2", "uid-2", `failed to get system disk image "two": not found`)
	second.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
	r := newAnnotationReconciler(t, first, second, md)

	_, err := r.Reconcile(context.Background(), requestFor(first))
	require.NoError(t, err)
	_, err = r.Reconcile(context.Background(), requestFor(second))
	require.NoError(t, err)

	records := annotationRecords(t, r, md)
	require.Len(t, records, 2)
	assert.Contains(t, records[0].Status.FailureMessage, "one")
	assert.Contains(t, records[1].Status.FailureMessage, "two")
}

func TestAnnotationReconcileNameReuseMarksTheOldUIDDeleted(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "old": not found`)
	r := newAnnotationReconciler(t, nm, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), nm))

	replacement := failingAnnotationMachine("worker-1", "uid-2", `failed to get system disk image "new": not found`)
	replacement.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
	require.NoError(t, r.Create(context.Background(), replacement))
	_, err = r.Reconcile(context.Background(), requestFor(replacement))
	require.NoError(t, err)

	records := annotationRecords(t, r, md)
	require.Len(t, records, 2)
	var old, next failurepropagation.FailureRecord
	for _, record := range records {
		switch record.Spec.NutanixMachineRef.UID {
		case "uid-1":
			old = record
		case "uid-2":
			next = record
		}
	}
	assert.True(t, old.Status.MachineDeleted)
	assert.True(t, old.Status.FailurePresentAtDeletion)
	assert.Contains(t, old.Status.FailureMessage, "old")
	assert.False(t, next.Status.MachineDeleted)
	assert.Contains(t, next.Status.FailureMessage, "new")
}

func TestAnnotationReconcilePrunesDeletedHistoryAndKeepsLiveFailures(t *testing.T) {
	t.Parallel()
	md := workerDeployment("prod-md-0", "md-uid")
	r := newAnnotationReconciler(t, md)
	for i := 0; i < failurepropagation.MaxAnnotationRecords; i++ {
		nm := failingAnnotationMachine(fmt.Sprintf("deleted-%02d", i), fmt.Sprintf("uid-%02d", i), "failed to create VM: task failed")
		nm.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
		require.NoError(t, r.Create(context.Background(), nm))
		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		require.NoError(t, r.Delete(context.Background(), nm))
		r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, &annotationRecordingQueue{})
		_, err = r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
	}
	require.Len(t, annotationRecords(t, r, md), failurepropagation.MaxAnnotationRecords)

	extra := failingAnnotationMachine("deleted-extra", "uid-extra", "failed to create VM extra: task failed")
	extra.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
	require.NoError(t, r.Create(context.Background(), extra))
	_, err := r.Reconcile(context.Background(), requestFor(extra))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), extra))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: extra}, &annotationRecordingQueue{})
	_, err = r.Reconcile(context.Background(), requestFor(extra))
	require.NoError(t, err)

	records := annotationRecords(t, r, md)
	require.Len(t, records, failurepropagation.MaxAnnotationRecords)
	for _, record := range records {
		assert.NotEqual(t, types.UID("uid-00"), record.Spec.NutanixMachineRef.UID)
	}

	live := failingAnnotationMachine("still-here", "uid-live", "failed to create VM live: task failed")
	live.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
	require.NoError(t, r.Create(context.Background(), live))
	_, err = r.Reconcile(context.Background(), requestFor(live))
	require.NoError(t, err)
	records = annotationRecords(t, r, md)
	assert.Len(t, records, failurepropagation.MaxAnnotationRecords+1)
	var foundLive bool
	deletedKept := 0
	for _, record := range records {
		if record.Spec.NutanixMachineRef.UID == "uid-live" {
			foundLive = true
			assert.False(t, record.Status.MachineDeleted)
			continue
		}
		assert.True(t, record.Status.MachineDeleted)
		deletedKept++
	}
	assert.True(t, foundLive)
	assert.Equal(t, failurepropagation.MaxAnnotationRecords, deletedKept)
}

func TestAnnotationReconcileDoesNotPruneLiveFailuresOverTheCap(t *testing.T) {
	t.Parallel()
	md := workerDeployment("prod-md-0", "md-uid")
	r := newAnnotationReconciler(t, md)
	for i := 0; i < failurepropagation.MaxAnnotationRecords+1; i++ {
		nm := failingAnnotationMachine(fmt.Sprintf("live-%02d", i), fmt.Sprintf("live-uid-%02d", i), "failed to create VM: task failed")
		nm.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: md.Name}
		require.NoError(t, r.Create(context.Background(), nm))
		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
	}
	assert.Len(t, annotationRecords(t, r, md), failurepropagation.MaxAnnotationRecords+1)
}

func TestAnnotationReconcileKeepsParentsWhenLookupFailsLater(t *testing.T) {
	t.Parallel()
	nm, machine, machineSet, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	r := newAnnotationReconciler(t, nm, machine, machineSet, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), machine))

	nm.Status.FailureMessage = ptr.To(`failed to get system disk image "still-missing": not found`)
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	got := annotationRecords(t, r, md)[0]
	require.NotNil(t, got.Spec.MachineRef)
	assert.Equal(t, types.UID("machine-uid"), got.Spec.MachineRef.UID)
	require.NotNil(t, got.Spec.MachineDeploymentRef)
	assert.Equal(t, types.UID("md-uid"), got.Spec.MachineDeploymentRef.UID)
	assert.Contains(t, got.Status.FailureMessage, "still-missing")
}

func TestAnnotationReconcileNamespacesAreIsolated(t *testing.T) {
	t.Parallel()
	first := failingAnnotationMachine("worker-1", "uid-1", `failed to get system disk image "one": not found`)
	first.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: "prod-md-0"}
	second := failingAnnotationMachine("worker-1", "uid-2", `failed to get system disk image "two": not found`)
	second.Namespace = "other"
	second.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: "prod-md-0"}
	mdA := workerDeployment("prod-md-0", "md-a")
	mdB := workerDeployment("prod-md-0", "md-b")
	mdB.Namespace = "other"
	r := newAnnotationReconciler(t, first, second, mdA, mdB)

	_, err := r.Reconcile(context.Background(), requestFor(first))
	require.NoError(t, err)
	_, err = r.Reconcile(context.Background(), requestFor(second))
	require.NoError(t, err)

	assert.Contains(t, annotationRecords(t, r, mdA)[0].Status.FailureMessage, "one")
	assert.Contains(t, annotationRecords(t, r, mdB)[0].Status.FailureMessage, "two")
	assert.Len(t, annotationRecords(t, r, mdA), 1)
	assert.Len(t, annotationRecords(t, r, mdB), 1)
}

func TestAnnotationReconcileCorruptAnnotationIsReplaced(t *testing.T) {
	t.Parallel()
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	md.Annotations["infrastructure.cluster.x-k8s.io/nutanix-failure-records"] = "{not json"
	r := newAnnotationReconciler(t, nm, md)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	records := annotationRecords(t, r, md)
	require.Len(t, records, 1)
	assert.Contains(t, records[0].Status.FailureMessage, "missing-image")
	assert.True(t, json.Valid([]byte(getDeployment(t, r, md).Annotations[failurepropagation.AnnotationKey])))
}

func TestAnnotationReconcileTruncatedMessageAndResourceContextSurviveDeletion(t *testing.T) {
	t.Parallel()
	message := `failed to get system disk image "missing-image": ` + strings.Repeat("x", failurepropagation.MaxFailureMessageLength)
	nm, _, _, md, _ := workerGraph("worker-1", "uid-1", message)
	nm.Spec.Project = &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("team-a")}
	nm.Spec.AdditionalCategories = []infrav1.NutanixCategoryIdentifier{{Key: "app", Value: "api"}}
	r := newAnnotationReconciler(t, nm, md)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), nm))
	r.eventHandler().Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, &annotationRecordingQueue{})
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	got := annotationRecords(t, r, md)[0]
	assert.True(t, got.Status.FailureMessageTruncated)
	assert.Contains(t, got.Status.FailureMessage, "missing-image")
	require.NotNil(t, got.Status.ResourceContext.Project)
	assert.Equal(t, "team-a", got.Status.ResourceContext.Project.Name)
	require.Len(t, got.Status.ResourceContext.AdditionalCategories, 1)
	assert.Equal(t, "api", got.Status.ResourceContext.AdditionalCategories[0].Value)
	assert.True(t, got.Status.MachineDeleted)
}

type annotationRecordingQueue struct {
	items []reconcile.Request
}

func (q *annotationRecordingQueue) Add(item reconcile.Request) { q.items = append(q.items, item) }
func (q *annotationRecordingQueue) Len() int                   { return len(q.items) }
func (q *annotationRecordingQueue) Get() (reconcile.Request, bool) {
	return reconcile.Request{}, true
}
func (q *annotationRecordingQueue) Done(reconcile.Request) {}
func (q *annotationRecordingQueue) ShutDown()              {}
func (q *annotationRecordingQueue) ShutDownWithDrain()     {}
func (q *annotationRecordingQueue) ShuttingDown() bool     { return false }
func (q *annotationRecordingQueue) AddAfter(reconcile.Request, time.Duration) {
}
func (q *annotationRecordingQueue) AddRateLimited(reconcile.Request) {}
func (q *annotationRecordingQueue) Forget(reconcile.Request)         {}
func (q *annotationRecordingQueue) NumRequeues(reconcile.Request) int {
	return 0
}
func (q *annotationRecordingQueue) AddWithOpts(reconcile.Request, ...interface{}) {}

type capturePatchClient struct {
	client.Client
	data []byte
}

func (c *capturePatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	data, err := patch.Data(obj)
	if err != nil {
		return err
	}
	c.data = data
	return c.Client.Patch(ctx, obj, patch, opts...)
}

type failPatchClient struct {
	client.Client
	remaining int
	err       error
}

func (c *failPatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if c.remaining > 0 {
		c.remaining--
		return c.err
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func newAnnotationReconciler(t *testing.T, objs ...client.Object) *NutanixMachineFailureAnnotationReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	require.NoError(t, capiv1beta2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	r, err := NewNutanixMachineFailureAnnotationReconciler(c, scheme)
	require.NoError(t, err)
	return r
}

func requestFor(nm *infrav1.NutanixMachine) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: nm.Namespace, Name: nm.Name}}
}

func annotationMachine(name, uid string) *infrav1.NutanixMachine {
	return &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(uid)}}
}

func failingAnnotationMachine(name, uid, message string) *infrav1.NutanixMachine {
	nm := annotationMachine(name, uid)
	nm.Status.FailureReason = ptr.To("CreateError")
	nm.Status.FailureMessage = &message
	return nm
}

func annotationCAPIMachine(name, uid string) *capiv1beta2.Machine {
	return &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(uid)}}
}

func workerDeployment(name, uid string) *capiv1beta2.MachineDeployment {
	replicas := int32(3)
	return &capiv1beta2.MachineDeployment{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: "ns", UID: types.UID(uid),
		Annotations: map[string]string{"unrelated": "keep"},
	}, Spec: capiv1beta2.MachineDeploymentSpec{Replicas: &replicas}}
}

func kubeadmControlPlane(name, uid string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(kubeadmControlPlaneGroup + "/" + kubeadmControlPlaneVersion)
	obj.SetKind(kubeadmControlPlaneKind)
	obj.SetName(name)
	obj.SetNamespace("ns")
	obj.SetUID(types.UID(uid))
	return obj
}

func workerGraph(name, uid, message string) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *capiv1beta2.MachineSet, *capiv1beta2.MachineDeployment, *capiv1beta2.Cluster) {
	nm := failingAnnotationMachine(name, uid, message)
	nm.Labels = map[string]string{
		capiv1beta2.ClusterNameLabel:           "prod",
		capiv1beta2.MachineDeploymentNameLabel: "prod-md-0",
	}
	nm.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: capiv1beta2.GroupVersion.String(),
		Kind:       "Machine",
		Name:       name,
		UID:        "machine-uid",
	}}
	machine := annotationCAPIMachine(name, "machine-uid")
	machine.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: capiv1beta2.GroupVersion.String(),
		Kind:       "MachineSet",
		Name:       "prod-md-0-abc",
		UID:        "ms-uid",
	}}
	machineSet := &capiv1beta2.MachineSet{ObjectMeta: metav1.ObjectMeta{Name: "prod-md-0-abc", Namespace: "ns", UID: "ms-uid"}}
	machineSet.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: capiv1beta2.GroupVersion.String(),
		Kind:       "MachineDeployment",
		Name:       "prod-md-0",
		UID:        "md-uid",
	}}
	return nm, machine, machineSet, workerDeployment("prod-md-0", "md-uid"),
		&capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
}

func snapshotAnnotationInputs(t *testing.T, r *NutanixMachineFailureAnnotationReconciler, nm *infrav1.NutanixMachine, machine *capiv1beta2.Machine, md *capiv1beta2.MachineDeployment) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *capiv1beta2.MachineDeployment) {
	t.Helper()
	beforeNM := &infrav1.NutanixMachine{}
	beforeMachine := &capiv1beta2.Machine{}
	beforeMD := &capiv1beta2.MachineDeployment{}
	require.NoError(t, r.Get(context.Background(), requestFor(nm).NamespacedName, beforeNM))
	if machine != nil {
		require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(machine), beforeMachine))
	}
	if md != nil {
		require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(md), beforeMD))
	}
	return beforeNM, beforeMachine, beforeMD
}

func assertAnnotationMachinesUntouched(t *testing.T, r *NutanixMachineFailureAnnotationReconciler, nm *infrav1.NutanixMachine, machine *capiv1beta2.Machine) {
	t.Helper()
	gotNM := &infrav1.NutanixMachine{}
	require.NoError(t, r.Get(context.Background(), requestFor(nm).NamespacedName, gotNM))
	assert.Equal(t, nm.Spec, gotNM.Spec)
	assert.Equal(t, nm.Status, gotNM.Status)
	assert.Equal(t, nm.Finalizers, gotNM.Finalizers)
	assert.Equal(t, nm.Annotations, gotNM.Annotations)
	assert.Equal(t, nm.Labels, gotNM.Labels)
	if machine == nil || machine.Name == "" {
		return
	}
	gotMachine := &capiv1beta2.Machine{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(machine), gotMachine))
	assert.Equal(t, machine.Spec, gotMachine.Spec)
	assert.Equal(t, machine.Status, gotMachine.Status)
	assert.Equal(t, machine.Annotations, gotMachine.Annotations)
	assert.Equal(t, machine.Labels, gotMachine.Labels)
}

func assertDeploymentUntouched(t *testing.T, r *NutanixMachineFailureAnnotationReconciler, md *capiv1beta2.MachineDeployment) {
	t.Helper()
	got := getDeployment(t, r, md)
	assert.Equal(t, md.Spec, got.Spec)
	assert.Equal(t, md.Status, got.Status)
	assert.Equal(t, md.Annotations, got.Annotations)
	assert.Equal(t, md.Labels, got.Labels)
}

func getDeployment(t *testing.T, r *NutanixMachineFailureAnnotationReconciler, md *capiv1beta2.MachineDeployment) *capiv1beta2.MachineDeployment {
	t.Helper()
	got := &capiv1beta2.MachineDeployment{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(md), got))
	return got
}

func mustAnnotationDocument(t *testing.T, records ...failurepropagation.FailureRecord) string {
	t.Helper()
	raw, err := json.Marshal(failurepropagation.FailureDocument{Records: records})
	require.NoError(t, err)
	return string(raw)
}

type kcpMissingClient struct {
	client.Client
}

func (c kcpMissingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == kubeadmControlPlaneKind {
		return &meta.NoKindMatchError{
			GroupKind:        schema.GroupKind{Group: kubeadmControlPlaneGroup, Kind: kubeadmControlPlaneKind},
			SearchedVersions: []string{kubeadmControlPlaneVersion},
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c kcpMissingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if u, ok := list.(*unstructured.UnstructuredList); ok && strings.Contains(u.GetAPIVersion(), kubeadmControlPlaneGroup) {
		return &meta.NoKindMatchError{
			GroupKind:        schema.GroupKind{Group: kubeadmControlPlaneGroup, Kind: kubeadmControlPlaneKind},
			SearchedVersions: []string{kubeadmControlPlaneVersion},
		}
	}
	return c.Client.List(ctx, list, opts...)
}

func annotationRecords(t *testing.T, r *NutanixMachineFailureAnnotationReconciler, obj client.Object) []failurepropagation.FailureRecord {
	t.Helper()
	current := obj.DeepCopyObject().(client.Object)
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(obj), current))
	raw := current.GetAnnotations()[failurepropagation.AnnotationKey]
	if raw == "" {
		return nil
	}
	var doc failurepropagation.FailureDocument
	require.NoError(t, json.Unmarshal([]byte(raw), &doc))
	return doc.Records
}
