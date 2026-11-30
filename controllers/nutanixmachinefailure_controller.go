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
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"time"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/failurepropagation"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// NutanixMachineFailureReconciler copies NutanixMachine failures onto
// NutanixMachineFailure records that outlive Machine Health Check replacement.
// It never writes NutanixMachine or Machine objects.
type NutanixMachineFailureReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	controllerConfig *ControllerConfig

	tombstones tombstoneCache
}

// tombstoneCache holds the last NutanixMachine seen in a delete event.
// Reconcile only receives the name after the object is gone, and the failure
// text has to be copied from that last copy.
type tombstoneCache struct {
	mu    sync.Mutex
	items map[types.NamespacedName]*infrav1.NutanixMachine
}

func (c *tombstoneCache) store(nm *infrav1.NutanixMachine) {
	if nm == nil || nm.Name == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[types.NamespacedName]*infrav1.NutanixMachine)
	}
	c.items[client.ObjectKeyFromObject(nm)] = nm.DeepCopy()
}

func (c *tombstoneCache) take(key types.NamespacedName) *infrav1.NutanixMachine {
	c.mu.Lock()
	defer c.mu.Unlock()
	nm := c.items[key]
	delete(c.items, key)
	return nm
}

func (c *tombstoneCache) forget(key types.NamespacedName) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.items, key)
}

// NewNutanixMachineFailureReconciler constructs the failure-record controller.
func NewNutanixMachineFailureReconciler(c client.Client, scheme *runtime.Scheme, copts ...ControllerConfigOpts) (*NutanixMachineFailureReconciler, error) {
	controllerConf := &ControllerConfig{}
	for _, opt := range copts {
		if err := opt(controllerConf); err != nil {
			return nil, err
		}
	}
	return &NutanixMachineFailureReconciler{
		Client:           c,
		Scheme:           scheme,
		controllerConfig: controllerConf,
	}, nil
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixmachines,verbs=get;list;watch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixmachinefailures,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixmachinefailures/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machinesets,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machinedeployments,verbs=get;list;watch

// SetupWithManager registers the controller. NutanixMachine is watched, not owned:
// owning it would delete the failure record together with the machine.
func (r *NutanixMachineFailureReconciler) SetupWithManager(mgr ctrl.Manager) error {
	copts := controller.Options{
		MaxConcurrentReconciles: r.controllerConfig.MaxConcurrentReconciles,
		RateLimiter:             r.controllerConfig.RateLimiter,
		SkipNameValidation:      ptr.To(r.controllerConfig.SkipNameValidation),
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("nutanixmachinefailure-controller").
		Watches(&infrav1.NutanixMachine{}, r.eventHandler()).
		WithOptions(copts).
		Complete(r)
}

func (r *NutanixMachineFailureReconciler) eventHandler() handler.TypedEventHandler[client.Object, reconcile.Request] {
	enqueue := func(obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		if obj == nil || q == nil {
			return
		}
		q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
	}
	return &handler.TypedFuncs[client.Object, reconcile.Request]{
		CreateFunc: func(_ context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(e.Object, q)
		},
		UpdateFunc: func(_ context.Context, e event.TypedUpdateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(e.ObjectNew, q)
		},
		DeleteFunc: func(_ context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if nm, ok := e.Object.(*infrav1.NutanixMachine); ok {
				r.tombstones.store(nm)
			}
			enqueue(e.Object, q)
		},
		GenericFunc: func(_ context.Context, e event.TypedGenericEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(e.Object, q)
		},
	}
}

// Reconcile copies a failure off the NutanixMachine, or marks the existing
// record retained when the NutanixMachine has been deleted.
func (r *NutanixMachineFailureReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	nm := &infrav1.NutanixMachine{}
	err := r.Get(ctx, req.NamespacedName, nm)
	if apierrors.IsNotFound(err) {
		return r.reconcileDeleted(ctx, req.NamespacedName)
	}
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("get NutanixMachine %s: %w", req.NamespacedName, err)
	}
	r.tombstones.forget(req.NamespacedName)
	return r.reconcileLive(ctx, nm)
}

func (r *NutanixMachineFailureReconciler) reconcileDeleted(ctx context.Context, key types.NamespacedName) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	if tomb := r.tombstones.take(key); tomb != nil {
		obs := failurepropagation.Observe(tomb, true)
		if obs.Record {
			if err := r.applyObservation(ctx, tomb, obs); err != nil {
				return reconcile.Result{}, err
			}
		}
	}
	if err := r.markNameDeleted(ctx, key); err != nil {
		return reconcile.Result{}, err
	}
	log.V(1).Info("retained NutanixMachine failure records after the machine was removed", "nutanixMachine", key)
	return reconcile.Result{}, nil
}

func (r *NutanixMachineFailureReconciler) reconcileLive(ctx context.Context, nm *infrav1.NutanixMachine) (reconcile.Result, error) {
	deleted := !nm.DeletionTimestamp.IsZero()
	obs := failurepropagation.Observe(nm, deleted)
	if obs.Record {
		if err := r.applyObservation(ctx, nm, obs); err != nil {
			return reconcile.Result{}, err
		}
	} else if obs.Recovered {
		if err := r.markRecovered(ctx, nm); err != nil {
			return reconcile.Result{}, err
		}
	}
	if err := r.markStaleUIDsDeleted(ctx, nm); err != nil {
		return reconcile.Result{}, err
	}
	if err := r.prune(ctx, nm.Namespace, clusterName(nm)); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

func (r *NutanixMachineFailureReconciler) applyObservation(ctx context.Context, nm *infrav1.NutanixMachine, obs failurepropagation.Observation) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &infrav1.NutanixMachineFailure{}
		key := types.NamespacedName{Namespace: nm.Namespace, Name: failureRecordName(nm.UID)}
		err := r.Get(ctx, key, current)
		if apierrors.IsNotFound(err) {
			return r.createFailure(ctx, nm, obs)
		}
		if err != nil {
			return fmt.Errorf("get NutanixMachineFailure %s: %w", key, err)
		}
		return r.updateFailure(ctx, current, nm, obs)
	})
}

func (r *NutanixMachineFailureReconciler) createFailure(ctx context.Context, nm *infrav1.NutanixMachine, obs failurepropagation.Observation) error {
	now := metav1.Now()
	obj := r.newFailure(ctx, nm)
	status, _ := mergeStatus(infrav1.NutanixMachineFailureStatus{}, obs.Status, now)
	if err := r.Create(ctx, obj); err != nil {
		return fmt.Errorf("create NutanixMachineFailure %s/%s: %w", obj.Namespace, obj.Name, err)
	}
	obj.Status = status
	if err := r.Status().Update(ctx, obj); err != nil {
		return fmt.Errorf("update NutanixMachineFailure status %s/%s: %w", obj.Namespace, obj.Name, err)
	}
	ctrl.LoggerFrom(ctx).Info("preserved NutanixMachine failure",
		"nutanixMachineFailure", obj.Name,
		"nutanixMachine", nm.Name,
		"reason", status.FailureReason,
		"resources", status.FailedResources,
		"machineDeleted", status.MachineDeleted,
	)
	return nil
}

func (r *NutanixMachineFailureReconciler) updateFailure(ctx context.Context, current *infrav1.NutanixMachineFailure, nm *infrav1.NutanixMachine, obs failurepropagation.Observation) error {
	now := metav1.Now()
	desired := r.newFailure(ctx, nm)
	preserveUnresolvedParents(current, desired)
	desired.ResourceVersion = current.ResourceVersion
	status, statusChanged := mergeStatus(current.Status, obs.Status, now)
	specChanged := !equality.Semantic.DeepEqual(current.Spec, desired.Spec) || !equality.Semantic.DeepEqual(current.Labels, desired.Labels) || !equality.Semantic.DeepEqual(current.OwnerReferences, desired.OwnerReferences)
	if specChanged {
		current.Spec = desired.Spec
		current.Labels = desired.Labels
		current.OwnerReferences = desired.OwnerReferences
		current.Annotations = desired.Annotations
		if err := r.Update(ctx, current); err != nil {
			return fmt.Errorf("update NutanixMachineFailure %s/%s: %w", current.Namespace, current.Name, err)
		}
	}
	if !statusChanged {
		return nil
	}
	current.Status = status
	if err := r.Status().Update(ctx, current); err != nil {
		return fmt.Errorf("update NutanixMachineFailure status %s/%s: %w", current.Namespace, current.Name, err)
	}
	return nil
}

func (r *NutanixMachineFailureReconciler) newFailure(ctx context.Context, nm *infrav1.NutanixMachine) *infrav1.NutanixMachineFailure {
	parents := r.resolveParents(ctx, nm)
	obj := &infrav1.NutanixMachineFailure{
		ObjectMeta: metav1.ObjectMeta{
			Name:      failureRecordName(nm.UID),
			Namespace: nm.Namespace,
			Labels:    failureLabels(nm, parents),
		},
		Spec: failureSpec(nm, parents),
	}
	if parents.ClusterUID != "" {
		obj.OwnerReferences = []metav1.OwnerReference{{
			APIVersion:         capiv1beta2.GroupVersion.String(),
			Kind:               "Cluster",
			Name:               parents.ClusterName,
			UID:                parents.ClusterUID,
			Controller:         ptr.To(false),
			BlockOwnerDeletion: ptr.To(false),
		}}
	}
	return obj
}

func (r *NutanixMachineFailureReconciler) markRecovered(ctx context.Context, nm *infrav1.NutanixMachine) error {
	if nm.UID == "" {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &infrav1.NutanixMachineFailure{}
		key := types.NamespacedName{Namespace: nm.Namespace, Name: failureRecordName(nm.UID)}
		err := r.Get(ctx, key, current)
		if apierrors.IsNotFound(err) || current.Status.Recovered {
			return nil
		}
		if err != nil {
			return err
		}
		now := metav1.Now()
		current.Status.Recovered = true
		current.Status.RecoveredTime = &now
		return r.Status().Update(ctx, current)
	})
}

func (r *NutanixMachineFailureReconciler) markNameDeleted(ctx context.Context, key types.NamespacedName) error {
	list := &infrav1.NutanixMachineFailureList{}
	if err := r.List(ctx, list,
		client.InNamespace(key.Namespace),
		client.MatchingLabels{infrav1.NutanixMachineFailureNameLabel: key.Name},
	); err != nil {
		return fmt.Errorf("list NutanixMachineFailure for %s: %w", key, err)
	}
	for i := range list.Items {
		if err := r.markDeleted(ctx, &list.Items[i]); err != nil {
			return err
		}
	}
	return nil
}

func (r *NutanixMachineFailureReconciler) markStaleUIDsDeleted(ctx context.Context, nm *infrav1.NutanixMachine) error {
	if nm.Name == "" {
		return nil
	}
	list := &infrav1.NutanixMachineFailureList{}
	if err := r.List(ctx, list,
		client.InNamespace(nm.Namespace),
		client.MatchingLabels{infrav1.NutanixMachineFailureNameLabel: nm.Name},
	); err != nil {
		return fmt.Errorf("list stale NutanixMachineFailure for %s/%s: %w", nm.Namespace, nm.Name, err)
	}
	current := string(nm.UID)
	for i := range list.Items {
		item := &list.Items[i]
		if item.Labels[infrav1.NutanixMachineFailureUIDLabel] == current {
			continue
		}
		if err := r.markDeleted(ctx, item); err != nil {
			return err
		}
	}
	return nil
}

func (r *NutanixMachineFailureReconciler) markDeleted(ctx context.Context, item *infrav1.NutanixMachineFailure) error {
	if item.Status.MachineDeleted {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &infrav1.NutanixMachineFailure{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(item), current); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if current.Status.MachineDeleted {
			return nil
		}
		now := metav1.Now()
		current.Status.MachineDeleted = true
		current.Status.MachineDeletedTime = &now
		if !current.Status.Recovered && (current.Status.FailureReason != "" || current.Status.FailureMessage != "") {
			current.Status.FailurePresentAtDeletion = true
		}
		return r.Status().Update(ctx, current)
	})
}

func (r *NutanixMachineFailureReconciler) prune(ctx context.Context, namespace, cluster string) error {
	list := &infrav1.NutanixMachineFailureList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list NutanixMachineFailure in %s: %w", namespace, err)
	}
	var group []infrav1.NutanixMachineFailure
	for i := range list.Items {
		if list.Items[i].Spec.ClusterName != cluster {
			continue
		}
		group = append(group, list.Items[i])
	}
	excess := len(group) - infrav1.MaxNutanixMachineFailuresPerCluster
	if excess <= 0 {
		return nil
	}
	deleted := deletedRecordsOldestFirst(group)
	if excess > len(deleted) {
		excess = len(deleted)
	}
	for i := 0; i < excess; i++ {
		item := &deleted[i]
		if err := r.Delete(ctx, item); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("prune NutanixMachineFailure %s/%s: %w", item.Namespace, item.Name, err)
		}
	}
	return nil
}

func deletedRecordsOldestFirst(items []infrav1.NutanixMachineFailure) []infrav1.NutanixMachineFailure {
	var deleted []infrav1.NutanixMachineFailure
	for i := range items {
		if items[i].Status.MachineDeleted {
			deleted = append(deleted, items[i])
		}
	}
	for i := 1; i < len(deleted); i++ {
		for j := i; j > 0; j-- {
			if !recordTime(deleted[j]).Before(recordTime(deleted[j-1])) {
				break
			}
			deleted[j], deleted[j-1] = deleted[j-1], deleted[j]
		}
	}
	return deleted
}

func recordTime(item infrav1.NutanixMachineFailure) time.Time {
	if item.Status.MachineDeletedTime != nil && !item.Status.MachineDeletedTime.IsZero() {
		return item.Status.MachineDeletedTime.Time
	}
	if !item.Status.LastObservedTime.IsZero() {
		return item.Status.LastObservedTime.Time
	}
	return item.CreationTimestamp.Time
}

type machineParents struct {
	ClusterName        string
	ClusterUID         types.UID
	MachineName        string
	MachineUID         types.UID
	MachineSetName     string
	MachineSetUID      types.UID
	DeploymentName     string
	DeploymentUID      types.UID
	ControlPlaneName   string
	ControlPlaneUID    types.UID
	ControlPlaneKind   string
	ControlPlaneAPIVer string
}

func (r *NutanixMachineFailureReconciler) resolveParents(ctx context.Context, nm *infrav1.NutanixMachine) machineParents {
	parents := machineParents{ClusterName: clusterName(nm)}
	if parents.ClusterName != "" {
		cluster := &capiv1beta2.Cluster{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: nm.Namespace, Name: parents.ClusterName}, cluster); err == nil {
			parents.ClusterUID = cluster.UID
		}
	}
	parents.DeploymentName = label(nm, capiv1beta2.MachineDeploymentNameLabel)
	parents.ControlPlaneName = label(nm, capiv1beta2.MachineControlPlaneNameLabel)

	machine := r.machineFromOwner(ctx, nm)
	if machine == nil {
		return parents
	}
	parents.MachineName = machine.Name
	parents.MachineUID = machine.UID
	r.fillOwners(ctx, nm.Namespace, machine.OwnerReferences, &parents)
	return parents
}

func (r *NutanixMachineFailureReconciler) machineFromOwner(ctx context.Context, nm *infrav1.NutanixMachine) *capiv1beta2.Machine {
	for i := range nm.OwnerReferences {
		ref := nm.OwnerReferences[i]
		if ref.Kind != "Machine" {
			continue
		}
		machine := &capiv1beta2.Machine{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: nm.Namespace, Name: ref.Name}, machine); err != nil {
			return nil
		}
		return machine
	}
	return nil
}

func (r *NutanixMachineFailureReconciler) fillOwners(ctx context.Context, namespace string, refs []metav1.OwnerReference, parents *machineParents) {
	for i := range refs {
		ref := refs[i]
		switch {
		case ref.Kind == "MachineSet":
			parents.MachineSetName = ref.Name
			parents.MachineSetUID = ref.UID
			ms := &capiv1beta2.MachineSet{}
			if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, ms); err == nil {
				r.fillOwners(ctx, namespace, ms.OwnerReferences, parents)
			}
		case ref.Kind == "MachineDeployment":
			parents.DeploymentName = ref.Name
			parents.DeploymentUID = ref.UID
		case strings.Contains(ref.Kind, "ControlPlane"):
			parents.ControlPlaneName = ref.Name
			parents.ControlPlaneUID = ref.UID
			parents.ControlPlaneKind = ref.Kind
			parents.ControlPlaneAPIVer = ref.APIVersion
		}
	}
}

func preserveUnresolvedParents(previous, desired *infrav1.NutanixMachineFailure) {
	if len(desired.OwnerReferences) == 0 {
		desired.OwnerReferences = previous.OwnerReferences
	}
	if desired.Spec.ClusterName == "" {
		desired.Spec.ClusterName = previous.Spec.ClusterName
	}
	desired.Spec.MachineRef = mergeObjectRef(previous.Spec.MachineRef, desired.Spec.MachineRef)
	desired.Spec.MachineSetRef = mergeObjectRef(previous.Spec.MachineSetRef, desired.Spec.MachineSetRef)
	desired.Spec.MachineDeploymentRef = mergeObjectRef(previous.Spec.MachineDeploymentRef, desired.Spec.MachineDeploymentRef)
	desired.Spec.ControlPlaneRef = mergeObjectRef(previous.Spec.ControlPlaneRef, desired.Spec.ControlPlaneRef)
}

func mergeObjectRef(previous, desired *infrav1.FailureObjectRef) *infrav1.FailureObjectRef {
	if desired == nil {
		return previous
	}
	if previous == nil {
		return desired
	}
	if desired.Name == "" {
		desired.Name = previous.Name
	}
	if desired.UID == "" {
		desired.UID = previous.UID
	}
	if desired.Kind == "" {
		desired.Kind = previous.Kind
	}
	if desired.APIVersion == "" {
		desired.APIVersion = previous.APIVersion
	}
	return desired
}

func failureSpec(nm *infrav1.NutanixMachine, parents machineParents) infrav1.NutanixMachineFailureSpec {
	spec := infrav1.NutanixMachineFailureSpec{
		ClusterName: parents.ClusterName,
		NutanixMachineRef: infrav1.FailureObjectRef{
			Name: nm.Name,
			UID:  nm.UID,
		},
	}
	if parents.MachineName != "" {
		spec.MachineRef = &infrav1.FailureObjectRef{Name: parents.MachineName, UID: parents.MachineUID}
	}
	if parents.MachineSetName != "" {
		spec.MachineSetRef = &infrav1.FailureObjectRef{Name: parents.MachineSetName, UID: parents.MachineSetUID}
	}
	if parents.DeploymentName != "" {
		spec.MachineDeploymentRef = &infrav1.FailureObjectRef{Name: parents.DeploymentName, UID: parents.DeploymentUID}
	}
	if parents.ControlPlaneName != "" {
		spec.ControlPlaneRef = &infrav1.FailureObjectRef{
			Name:       parents.ControlPlaneName,
			UID:        parents.ControlPlaneUID,
			Kind:       parents.ControlPlaneKind,
			APIVersion: parents.ControlPlaneAPIVer,
		}
	}
	return spec
}

func failureLabels(nm *infrav1.NutanixMachine, parents machineParents) map[string]string {
	labels := map[string]string{
		infrav1.NutanixMachineFailureNameLabel: nm.Name,
	}
	if nm.UID != "" {
		labels[infrav1.NutanixMachineFailureUIDLabel] = string(nm.UID)
	}
	if parents.ClusterName != "" {
		labels[capiv1beta2.ClusterNameLabel] = parents.ClusterName
	}
	if parents.DeploymentName != "" {
		labels[capiv1beta2.MachineDeploymentNameLabel] = parents.DeploymentName
	}
	if parents.ControlPlaneName != "" {
		labels[capiv1beta2.MachineControlPlaneNameLabel] = parents.ControlPlaneName
	}
	return labels
}

func mergeStatus(previous, observed infrav1.NutanixMachineFailureStatus, now metav1.Time) (infrav1.NutanixMachineFailureStatus, bool) {
	merged := observed
	if previous.FirstObservedTime.IsZero() {
		merged.FirstObservedTime = now
		merged.ObservationCount = 1
	} else {
		merged.FirstObservedTime = previous.FirstObservedTime
		merged.ObservationCount = previous.ObservationCount
		if !failureDetailsEqual(previous, observed) {
			merged.ObservationCount++
		}
	}
	if failureDetailsEqual(previous, observed) && !previous.LastObservedTime.IsZero() {
		merged.LastObservedTime = previous.LastObservedTime
	} else {
		merged.LastObservedTime = now
	}
	merged.Recovered = false
	merged.RecoveredTime = nil
	if previous.MachineDeleted || observed.MachineDeleted {
		merged.MachineDeleted = true
		switch {
		case previous.MachineDeletedTime != nil:
			merged.MachineDeletedTime = previous.MachineDeletedTime
		default:
			merged.MachineDeletedTime = &now
		}
	}
	merged.FailurePresentAtDeletion = previous.FailurePresentAtDeletion || observed.FailurePresentAtDeletion
	return merged, !equality.Semantic.DeepEqual(previous, merged)
}

func failureDetailsEqual(a, b infrav1.NutanixMachineFailureStatus) bool {
	return a.FailureReason == b.FailureReason &&
		a.FailureMessage == b.FailureMessage &&
		a.FailureMessageTruncated == b.FailureMessageTruncated &&
		a.FailureReasonSource == b.FailureReasonSource &&
		a.MachineFailureReason == b.MachineFailureReason &&
		a.MachineFailureMessage == b.MachineFailureMessage &&
		equality.Semantic.DeepEqual(a.FailedResources, b.FailedResources) &&
		equality.Semantic.DeepEqual(a.InvolvedResources, b.InvolvedResources) &&
		equality.Semantic.DeepEqual(a.Conditions, b.Conditions) &&
		equality.Semantic.DeepEqual(a.ResourceContext, b.ResourceContext)
}

func failureRecordName(uid types.UID) string {
	sum := sha256.Sum256([]byte(string(uid)))
	return fmt.Sprintf("nmf-%x", sum[:8])
}

func clusterName(nm *infrav1.NutanixMachine) string {
	return label(nm, capiv1beta2.ClusterNameLabel)
}

func label(nm *infrav1.NutanixMachine, key string) string {
	if nm.Labels == nil {
		return ""
	}
	return nm.Labels[key]
}
