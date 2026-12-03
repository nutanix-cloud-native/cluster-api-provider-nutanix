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
	"fmt"
	"strings"
	"testing"
	"time"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/failurepropagation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
}

func TestReconcileDoesNotWriteMachineObjectsWhenNothingFailed(t *testing.T) {
	t.Parallel()
	nm := nutanixMachine("worker-1", "uid-1")
	machine := capiMachine("worker-1", "machine-uid")
	r := newFailureReconciler(t, nm, machine)
	beforeNM := &infrav1.NutanixMachine{}
	beforeMachine := &capiv1beta2.Machine{}
	require.NoError(t, r.Get(context.Background(), requestFor(nm).NamespacedName, beforeNM))
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: machine.Namespace, Name: machine.Name}, beforeMachine))

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	assertMachineUntouched(t, r, beforeNM, beforeMachine)
	assert.Empty(t, listFailures(t, r, nm.Namespace).Items)
}

func TestReconcilePreservesTerminalFailureAndOwnerChain(t *testing.T) {
	t.Parallel()
	nm := failingMachine("worker-1", "uid-1", `failed to get system disk image "missing-image": not found`)
	nm.Labels = map[string]string{
		capiv1beta2.ClusterNameLabel:           "prod",
		capiv1beta2.MachineDeploymentNameLabel: "prod-md-0",
	}
	nm.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: capiv1beta2.GroupVersion.String(),
		Kind:       "Machine",
		Name:       "worker-1",
		UID:        "machine-uid",
	}}
	nm.Spec.Image = &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("missing-image")}
	nm.Spec.Subnets = []infrav1.NutanixResourceIdentifier{{Type: infrav1.NutanixIdentifierName, Name: ptr.To("vlan0")}}
	machine := capiMachine("worker-1", "machine-uid")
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
	cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
	r := newFailureReconciler(t, nm, machine, machineSet, cluster)
	beforeNM := &infrav1.NutanixMachine{}
	beforeMachine := &capiv1beta2.Machine{}
	require.NoError(t, r.Get(context.Background(), requestFor(nm).NamespacedName, beforeNM))
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: machine.Namespace, Name: machine.Name}, beforeMachine))

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assertMachineUntouched(t, r, beforeNM, beforeMachine)

	got := getFailure(t, r, nm)
	assert.Equal(t, "CreateError", got.Status.FailureReason)
	assert.Contains(t, got.Status.FailureMessage, "missing-image")
	assert.Equal(t, []string{infrav1.FailureResourceImage}, got.Status.FailedResources)
	assert.Contains(t, got.Status.InvolvedResources, infrav1.FailureResourceSubnet)
	require.NotNil(t, got.Status.ResourceContext.Image)
	assert.Equal(t, "missing-image", got.Status.ResourceContext.Image.Name)
	assert.Equal(t, "prod", got.Spec.ClusterName)
	require.NotNil(t, got.Spec.MachineRef)
	assert.Equal(t, types.UID("machine-uid"), got.Spec.MachineRef.UID)
	require.NotNil(t, got.Spec.MachineSetRef)
	assert.Equal(t, "prod-md-0-abc", got.Spec.MachineSetRef.Name)
	require.NotNil(t, got.Spec.MachineDeploymentRef)
	assert.Equal(t, types.UID("md-uid"), got.Spec.MachineDeploymentRef.UID)
	require.Len(t, got.OwnerReferences, 1)
	assert.Equal(t, "Cluster", got.OwnerReferences[0].Kind)
	assert.Equal(t, types.UID("cluster-uid"), got.OwnerReferences[0].UID)
	assert.False(t, ptr.Deref(got.OwnerReferences[0].Controller, true))
	assert.False(t, ptr.Deref(got.OwnerReferences[0].BlockOwnerDeletion, true))
	assert.Equal(t, int32(1), got.Status.ObservationCount)
	assert.False(t, got.Status.FirstObservedTime.IsZero())

	rv := got.ResourceVersion
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	again := getFailure(t, r, nm)
	assert.Equal(t, rv, again.ResourceVersion, "an unchanged failure must not be written again")
	assert.Equal(t, int32(1), again.Status.ObservationCount)

	nm.Status.FailureMessage = ptr.To("failed to get system disk image \"other-image\": not found")
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	updated := getFailure(t, r, nm)
	assert.Equal(t, int32(2), updated.Status.ObservationCount)
	assert.Equal(t, got.Status.FirstObservedTime, updated.Status.FirstObservedTime)
	assert.Contains(t, updated.Status.FailureMessage, "other-image")
}

func TestReconcileKeepsConditionFailureBeforeFailureReasonIsSet(t *testing.T) {
	t.Parallel()
	nm := nutanixMachine("worker-1", "uid-1")
	nm.Status.Conditions = []capiv1beta1.Condition{{
		Type:     infrav1.VMProvisionedCondition,
		Status:   corev1.ConditionFalse,
		Severity: capiv1beta1.ConditionSeverityError,
		Reason:   infrav1.VMProvisionedTaskFailed,
		Message:  "Prism VM create failed (attempt 1/4); will retry after 30m0s: CATEGORY_NOT_FOUND",
	}}
	r := newFailureReconciler(t, nm)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	got := getFailure(t, r, nm)
	assert.Empty(t, got.Status.MachineFailureReason)
	assert.Equal(t, infrav1.FailureSourceCondition, got.Status.FailureReasonSource)
	assert.Contains(t, got.Status.FailureMessage, "CATEGORY_NOT_FOUND")
	assert.Contains(t, got.Status.FailedResources, infrav1.FailureResourceCategory)
	assert.Contains(t, got.Status.FailedResources, infrav1.FailureResourceVM)
}

func TestReconcileControlPlaneAndStandalone(t *testing.T) {
	t.Parallel()

	t.Run("control plane", func(t *testing.T) {
		t.Parallel()
		nm := failingMachine("cp-1", "uid-cp", "failed to create VM cp-1: task failed")
		nm.Labels = map[string]string{
			capiv1beta2.ClusterNameLabel:             "prod",
			capiv1beta2.MachineControlPlaneNameLabel: "prod-cp",
		}
		nm.OwnerReferences = []metav1.OwnerReference{{Kind: "Machine", Name: "cp-1", UID: "machine-uid"}}
		machine := capiMachine("cp-1", "machine-uid")
		machine.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "controlplane.cluster.x-k8s.io/v1beta2",
			Kind:       "KubeadmControlPlane",
			Name:       "prod-cp",
			UID:        "kcp-uid",
		}}
		r := newFailureReconciler(t, nm, machine)

		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		got := getFailure(t, r, nm)
		assert.Nil(t, got.Spec.MachineDeploymentRef)
		require.NotNil(t, got.Spec.ControlPlaneRef)
		assert.Equal(t, "KubeadmControlPlane", got.Spec.ControlPlaneRef.Kind)
		assert.Equal(t, types.UID("kcp-uid"), got.Spec.ControlPlaneRef.UID)
		assert.Equal(t, "prod-cp", got.Labels[capiv1beta2.MachineControlPlaneNameLabel])
	})

	t.Run("standalone without cluster object", func(t *testing.T) {
		t.Parallel()
		nm := failingMachine("alone", "uid-alone", "at least one subnet is needed to create the VM alone")
		nm.Labels = map[string]string{capiv1beta2.ClusterNameLabel: "missing-cluster"}
		r := newFailureReconciler(t, nm)

		_, err := r.Reconcile(context.Background(), requestFor(nm))
		require.NoError(t, err)
		got := getFailure(t, r, nm)
		assert.Equal(t, infrav1.FailureResourceSubnet, got.Status.FailedResources[0])
		assert.Empty(t, got.OwnerReferences, "a missing cluster must not block the record")
		assert.Equal(t, "missing-cluster", got.Spec.ClusterName)
		assert.Nil(t, got.Spec.MachineDeploymentRef)
	})
}

func TestReconcileRecoveryAndLaterFailure(t *testing.T) {
	t.Parallel()
	nm := failingMachine("worker-1", "uid-1", "failed to assign addresses to VM worker-1 with UUID abc: no ip")
	r := newFailureReconciler(t, nm)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	nm.Status.FailureReason = nil
	nm.Status.FailureMessage = nil
	nm.Status.Ready = true
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	recovered := getFailure(t, r, nm)
	assert.True(t, recovered.Status.Recovered)
	require.NotNil(t, recovered.Status.RecoveredTime)
	assert.Contains(t, recovered.Status.FailureMessage, "no ip", "recovery keeps the error text")
	assert.False(t, recovered.Status.MachineDeleted)

	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assert.Equal(t, recovered.ResourceVersion, getFailure(t, r, nm).ResourceVersion)

	nm.Status.Ready = false
	nm.Status.FailureReason = ptr.To("PowerOnError")
	nm.Status.FailureMessage = ptr.To("error occured while powering on VM worker-1: timeout")
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	failedAgain := getFailure(t, r, nm)
	assert.False(t, failedAgain.Status.Recovered)
	assert.Nil(t, failedAgain.Status.RecoveredTime)
	assert.Equal(t, "PowerOnError", failedAgain.Status.FailureReason)
	assert.Equal(t, []string{infrav1.FailureResourceVM}, failedAgain.Status.FailedResources)
}

func TestReconcileMachineDeletionKeepsTheRecord(t *testing.T) {
	t.Parallel()
	nm := failingMachine("worker-1", "uid-1", "failed to get the GPU list to create the VM worker-1: none")
	nm.Labels = map[string]string{capiv1beta2.MachineDeploymentNameLabel: "prod-md-0"}
	r := newFailureReconciler(t, nm)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	original := getFailure(t, r, nm)

	require.NoError(t, r.Delete(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	got := getFailure(t, r, nm)
	assert.Equal(t, original.Status.FailureMessage, got.Status.FailureMessage)
	assert.Equal(t, []string{infrav1.FailureResourceGPU}, got.Status.FailedResources)
	assert.True(t, got.Status.MachineDeleted)
	assert.True(t, got.Status.FailurePresentAtDeletion)
	require.NotNil(t, got.Status.MachineDeletedTime)
	require.NotNil(t, got.Spec.MachineDeploymentRef)
	assert.Equal(t, "prod-md-0", got.Spec.MachineDeploymentRef.Name)

	err = r.Get(context.Background(), requestFor(nm).NamespacedName, &infrav1.NutanixMachine{})
	assert.True(t, client.IgnoreNotFound(err) == nil)
}

func TestReconcileDeletionTimestampWhileObjectRemains(t *testing.T) {
	t.Parallel()
	nm := failingMachine("worker-1", "uid-1", "error occurred while adding boot type to vm spec: bad")
	now := metav1.Now()
	nm.DeletionTimestamp = &now
	nm.Finalizers = []string{"test.example.com/hold"}
	r := newFailureReconciler(t, nm)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	got := getFailure(t, r, nm)
	assert.True(t, got.Status.MachineDeleted)
	assert.True(t, got.Status.FailurePresentAtDeletion)
	assert.Equal(t, infrav1.FailureResourceBoot, got.Status.FailedResources[0])
	assert.Equal(t, nm.Finalizers, []string{"test.example.com/hold"}, "the failure controller must not remove finalizers")
}

func TestReconcileTombstoneCapturesInFlightCreate(t *testing.T) {
	t.Parallel()
	nm := nutanixMachine("worker-1", "uid-1")
	nm.Annotations = map[string]string{failurepropagation.VMCreationTaskIDAnnotation: "task-77"}
	nm.Labels = map[string]string{capiv1beta2.ClusterNameLabel: "prod"}
	r := newFailureReconciler(t)
	r.tombstones.store(nm)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	got := getFailure(t, r, nm)
	assert.Equal(t, infrav1.FailureSourceRemovedDuringVMCreate, got.Status.FailureReasonSource)
	assert.Contains(t, got.Status.FailureMessage, "task-77")
	assert.True(t, got.Status.MachineDeleted)
	assert.True(t, got.Status.FailurePresentAtDeletion)
	assert.Equal(t, "task-77", got.Status.ResourceContext.VMCreateTaskID)

	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assert.True(t, getFailure(t, r, nm).Status.MachineDeleted)
}

func TestReconcileDeleteEventStoresTombstone(t *testing.T) {
	t.Parallel()
	nm := failingMachine("worker-1", "uid-1", "prism VM create failed 4 times; not retrying: quota")
	r := newFailureReconciler(t, nm)
	q := &recordingQueue{}
	handler := r.eventHandler()
	handler.Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: nm}, q)

	require.Len(t, q.items, 1)
	stored := r.tombstones.take(requestFor(nm).NamespacedName)
	require.NotNil(t, stored)
	assert.Equal(t, nm.Status.FailureMessage, stored.Status.FailureMessage)
}

func TestReconcileHealthyDeleteDoesNotCreateARecord(t *testing.T) {
	t.Parallel()
	nm := nutanixMachine("worker-1", "uid-1")
	nm.Status.Ready = true
	r := newFailureReconciler(t)
	r.tombstones.store(nm)

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assert.Empty(t, listFailures(t, r, nm.Namespace).Items)
}

func TestReconcileRecoveredMachineDeletedDoesNotClaimFailureAtDeletion(t *testing.T) {
	t.Parallel()
	nm := failingMachine("worker-1", "uid-1", "failed to create VM worker-1: task failed")
	r := newFailureReconciler(t, nm)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	nm.Status.FailureReason = nil
	nm.Status.FailureMessage = nil
	nm.Status.Ready = true
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	require.NoError(t, r.Delete(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	got := getFailure(t, r, nm)
	assert.True(t, got.Status.MachineDeleted)
	assert.True(t, got.Status.Recovered)
	assert.False(t, got.Status.FailurePresentAtDeletion)
	assert.Contains(t, got.Status.FailureMessage, "task failed")
}

func TestReconcileNameReuseMarksTheOldUIDDeleted(t *testing.T) {
	t.Parallel()
	first := failingMachine("worker-1", "uid-old", "failed to create VM worker-1: first")
	r := newFailureReconciler(t, first)
	_, err := r.Reconcile(context.Background(), requestFor(first))
	require.NoError(t, err)

	require.NoError(t, r.Delete(context.Background(), first))
	second := failingMachine("worker-1", "uid-new", "failed to get the GPU list to create the VM worker-1: second")
	require.NoError(t, r.Create(context.Background(), second))
	_, err = r.Reconcile(context.Background(), requestFor(second))
	require.NoError(t, err)

	old := getFailure(t, r, first)
	neu := getFailure(t, r, second)
	assert.NotEqual(t, old.Name, neu.Name)
	assert.True(t, old.Status.MachineDeleted)
	assert.Contains(t, old.Status.FailureMessage, "first")
	assert.False(t, neu.Status.MachineDeleted)
	assert.Contains(t, neu.Status.FailureMessage, "second")
}

func TestReconcilePrunesDeletedHistoryAndKeepsLiveFailures(t *testing.T) {
	t.Parallel()
	nm := failingMachine("live", "uid-live", "failed to create VM live: still failing")
	nm.Labels = map[string]string{capiv1beta2.ClusterNameLabel: "prod"}
	var existing []client.Object
	existing = append(existing, nm)
	base := time.Now().Add(-time.Hour)
	for i := 0; i < infrav1.MaxNutanixMachineFailuresPerCluster; i++ {
		deletedAt := metav1.NewTime(base.Add(time.Duration(i) * time.Second))
		item := &infrav1.NutanixMachineFailure{
			ObjectMeta: metav1.ObjectMeta{
				Name:      failureName(i),
				Namespace: "ns",
				Labels:    map[string]string{infrav1.NutanixMachineFailureNameLabel: failureName(i)},
			},
			Spec: infrav1.NutanixMachineFailureSpec{
				ClusterName:       "prod",
				NutanixMachineRef: infrav1.FailureObjectRef{Name: failureName(i), UID: types.UID(failureName(i))},
			},
		}
		item.Status.MachineDeleted = true
		item.Status.MachineDeletedTime = &deletedAt
		item.Status.FailureMessage = failureName(i)
		existing = append(existing, item)
	}
	// A live failure in another cluster, and one in another namespace, must be left alone.
	otherCluster := &infrav1.NutanixMachineFailure{
		ObjectMeta: metav1.ObjectMeta{Name: "keep-other-cluster", Namespace: "ns"},
		Spec:       infrav1.NutanixMachineFailureSpec{ClusterName: "other", NutanixMachineRef: infrav1.FailureObjectRef{Name: "x", UID: "x"}},
	}
	otherCluster.Status.MachineDeleted = true
	otherNS := otherCluster.DeepCopy()
	otherNS.Name = "keep-other-ns"
	otherNS.Namespace = "other"
	otherNS.Spec.ClusterName = "prod"
	existing = append(existing, otherCluster, otherNS)

	r := newFailureReconciler(t, existing...)
	for i := 0; i < infrav1.MaxNutanixMachineFailuresPerCluster; i++ {
		item := &infrav1.NutanixMachineFailure{}
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: failureName(i)}, item))
		item.Status.MachineDeleted = true
		deletedAt := metav1.NewTime(base.Add(time.Duration(i) * time.Second))
		item.Status.MachineDeletedTime = &deletedAt
		item.Status.FailureMessage = failureName(i)
		require.NoError(t, r.Status().Update(context.Background(), item))
	}
	require.NoError(t, r.Status().Update(context.Background(), otherCluster))
	require.NoError(t, r.Status().Update(context.Background(), otherNS))

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	list := listFailures(t, r, "ns")
	prodDeleted := 0
	liveKept := false
	otherKept := false
	for i := range list.Items {
		item := &list.Items[i]
		switch {
		case item.Spec.ClusterName == "other":
			otherKept = true
		case item.Spec.NutanixMachineRef.UID == nm.UID:
			liveKept = true
			assert.False(t, item.Status.MachineDeleted)
		case item.Status.MachineDeleted:
			prodDeleted++
			assert.NotEqual(t, failureName(0), item.Name, "the oldest deleted record is pruned")
		}
	}
	assert.True(t, liveKept)
	assert.True(t, otherKept)
	assert.Equal(t, infrav1.MaxNutanixMachineFailuresPerCluster-1, prodDeleted)
	assert.Equal(t, infrav1.MaxNutanixMachineFailuresPerCluster, prodDeleted+1)

	var otherNSGot infrav1.NutanixMachineFailure
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "other", Name: "keep-other-ns"}, &otherNSGot))
}

func TestReconcileDoesNotPruneLiveFailuresOverTheCap(t *testing.T) {
	t.Parallel()
	var objs []client.Object
	for i := 0; i < infrav1.MaxNutanixMachineFailuresPerCluster+5; i++ {
		item := &infrav1.NutanixMachineFailure{
			ObjectMeta: metav1.ObjectMeta{Name: failureName(i), Namespace: "ns"},
			Spec: infrav1.NutanixMachineFailureSpec{
				ClusterName:       "prod",
				NutanixMachineRef: infrav1.FailureObjectRef{Name: failureName(i), UID: types.UID(failureName(i))},
			},
		}
		item.Status.FailureMessage = "still here"
		objs = append(objs, item)
	}
	nm := nutanixMachine("healthy", "uid-healthy")
	nm.Status.Ready = true
	nm.Labels = map[string]string{capiv1beta2.ClusterNameLabel: "prod"}
	objs = append(objs, nm)
	r := newFailureReconciler(t, objs...)
	for i := 0; i < infrav1.MaxNutanixMachineFailuresPerCluster+5; i++ {
		item := &infrav1.NutanixMachineFailure{}
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: failureName(i)}, item))
		item.Status.FailureMessage = "still here"
		require.NoError(t, r.Status().Update(context.Background(), item))
	}

	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	assert.Len(t, listFailures(t, r, "ns").Items, infrav1.MaxNutanixMachineFailuresPerCluster+5)
}

func TestReconcileKeepsParentsWhenLookupFailsLater(t *testing.T) {
	t.Parallel()
	nm := failingMachine("worker-1", "uid-1", "failed to create VM worker-1: task failed")
	nm.Labels = map[string]string{
		capiv1beta2.ClusterNameLabel:           "prod",
		capiv1beta2.MachineDeploymentNameLabel: "prod-md-0",
	}
	nm.OwnerReferences = []metav1.OwnerReference{{Kind: "Machine", Name: "worker-1", UID: "machine-uid"}}
	machine := capiMachine("worker-1", "machine-uid")
	machine.OwnerReferences = []metav1.OwnerReference{{Kind: "MachineDeployment", Name: "prod-md-0", UID: "md-uid"}}
	cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "prod", Namespace: "ns", UID: "cluster-uid"}}
	r := newFailureReconciler(t, nm, machine, cluster)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	require.NoError(t, r.Delete(context.Background(), machine))
	require.NoError(t, r.Delete(context.Background(), cluster))
	nm.Status.FailureMessage = ptr.To("failed to create VM worker-1: task failed again")
	require.NoError(t, r.Update(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	got := getFailure(t, r, nm)
	require.NotNil(t, got.Spec.MachineRef)
	assert.Equal(t, types.UID("machine-uid"), got.Spec.MachineRef.UID)
	require.NotNil(t, got.Spec.MachineDeploymentRef)
	assert.Equal(t, types.UID("md-uid"), got.Spec.MachineDeploymentRef.UID)
	require.Len(t, got.OwnerReferences, 1)
	assert.Equal(t, types.UID("cluster-uid"), got.OwnerReferences[0].UID)
	assert.Contains(t, got.Status.FailureMessage, "again")
}

func TestReconcileNamespacesAreIsolated(t *testing.T) {
	t.Parallel()
	first := failingMachine("worker-1", "uid-1", "failed to create VM worker-1: one")
	second := failingMachine("worker-1", "uid-1", "failed to create VM worker-1: two")
	second.Namespace = "other"
	r := newFailureReconciler(t, first, second)
	_, err := r.Reconcile(context.Background(), requestFor(first))
	require.NoError(t, err)
	_, err = r.Reconcile(context.Background(), requestFor(second))
	require.NoError(t, err)

	assert.Contains(t, getFailure(t, r, first).Status.FailureMessage, "one")
	assert.Contains(t, getFailure(t, r, second).Status.FailureMessage, "two")
	assert.Len(t, listFailures(t, r, "ns").Items, 1)
	assert.Len(t, listFailures(t, r, "other").Items, 1)
}

func TestReconcileTruncatedMessageAndResourceContextSurviveDeletion(t *testing.T) {
	t.Parallel()
	message := `failed to get system disk image "missing-image": ` + strings.Repeat("x", infrav1.MaxFailureMessageLength)
	nm := failingMachine("worker-1", "uid-1", message)
	nm.Spec.Project = &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("team-a")}
	nm.Spec.AdditionalCategories = []infrav1.NutanixCategoryIdentifier{{Key: "app", Value: "api"}}
	r := newFailureReconciler(t, nm)
	_, err := r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)
	require.NoError(t, r.Delete(context.Background(), nm))
	_, err = r.Reconcile(context.Background(), requestFor(nm))
	require.NoError(t, err)

	got := getFailure(t, r, nm)
	assert.True(t, got.Status.FailureMessageTruncated)
	assert.Contains(t, got.Status.FailureMessage, "missing-image")
	require.NotNil(t, got.Status.ResourceContext.Project)
	assert.Equal(t, "team-a", got.Status.ResourceContext.Project.Name)
	require.Len(t, got.Status.ResourceContext.AdditionalCategories, 1)
	assert.Equal(t, "api", got.Status.ResourceContext.AdditionalCategories[0].Value)
	assert.True(t, got.Status.MachineDeleted)
}

type recordingQueue struct {
	items []reconcile.Request
}

func (q *recordingQueue) Add(item reconcile.Request) { q.items = append(q.items, item) }
func (q *recordingQueue) Len() int                   { return len(q.items) }
func (q *recordingQueue) Get() (reconcile.Request, bool) {
	return reconcile.Request{}, true
}
func (q *recordingQueue) Done(reconcile.Request) {}
func (q *recordingQueue) ShutDown()              {}
func (q *recordingQueue) ShutDownWithDrain()     {}
func (q *recordingQueue) ShuttingDown() bool     { return false }
func (q *recordingQueue) AddAfter(reconcile.Request, time.Duration) {
}
func (q *recordingQueue) AddRateLimited(reconcile.Request) {}
func (q *recordingQueue) Forget(reconcile.Request)         {}
func (q *recordingQueue) NumRequeues(reconcile.Request) int {
	return 0
}
func (q *recordingQueue) AddWithOpts(reconcile.Request, ...interface{}) {}

func newFailureReconciler(t *testing.T, objs ...client.Object) *NutanixMachineFailureReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	require.NoError(t, capiv1beta2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&infrav1.NutanixMachineFailure{}).
		Build()
	r, err := NewNutanixMachineFailureReconciler(c, scheme)
	require.NoError(t, err)
	return r
}

func nutanixMachine(name, uid string) *infrav1.NutanixMachine {
	return &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(uid)}}
}

func failingMachine(name, uid, message string) *infrav1.NutanixMachine {
	nm := nutanixMachine(name, uid)
	nm.Status.FailureReason = ptr.To("CreateError")
	nm.Status.FailureMessage = &message
	return nm
}

func capiMachine(name, uid string) *capiv1beta2.Machine {
	return &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(uid)}}
}

func requestFor(nm *infrav1.NutanixMachine) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: nm.Namespace, Name: nm.Name}}
}

func getFailure(t *testing.T, r *NutanixMachineFailureReconciler, nm *infrav1.NutanixMachine) *infrav1.NutanixMachineFailure {
	t.Helper()
	got := &infrav1.NutanixMachineFailure{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: nm.Namespace, Name: failureRecordName(nm.UID)}, got))
	return got
}

func listFailures(t *testing.T, r *NutanixMachineFailureReconciler, namespace string) *infrav1.NutanixMachineFailureList {
	t.Helper()
	list := &infrav1.NutanixMachineFailureList{}
	require.NoError(t, r.List(context.Background(), list, client.InNamespace(namespace)))
	return list
}

func assertMachineUntouched(t *testing.T, r *NutanixMachineFailureReconciler, nm *infrav1.NutanixMachine, machine *capiv1beta2.Machine) {
	t.Helper()
	gotNM := &infrav1.NutanixMachine{}
	require.NoError(t, r.Get(context.Background(), requestFor(nm).NamespacedName, gotNM))
	assert.Equal(t, nm.Spec, gotNM.Spec)
	assert.Equal(t, nm.Status, gotNM.Status)
	assert.Equal(t, nm.Finalizers, gotNM.Finalizers)
	assert.Equal(t, nm.Annotations, gotNM.Annotations)
	assert.Equal(t, nm.Labels, gotNM.Labels)
	if machine == nil {
		return
	}
	gotMachine := &capiv1beta2.Machine{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: machine.Namespace, Name: machine.Name}, gotMachine))
	assert.Equal(t, machine.Spec, gotMachine.Spec)
	assert.Equal(t, machine.Status, gotMachine.Status)
	assert.Equal(t, machine.Annotations, gotMachine.Annotations)
	assert.Equal(t, machine.Labels, gotMachine.Labels)
}

func failureName(i int) string {
	return fmt.Sprintf("deleted-%02d", i)
}
