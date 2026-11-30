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
	"sync"
	"time"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/failurepropagation"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

// kubeadmControlPlaneGVK is the common Cluster API control plane. Other control
// plane kinds fall back to the Cluster annotation.
const (
	kubeadmControlPlaneGroup   = "controlplane.cluster.x-k8s.io"
	kubeadmControlPlaneKind    = "KubeadmControlPlane"
	kubeadmControlPlaneVersion = "v1beta2"
)

// NutanixMachineFailureAnnotationReconciler copies NutanixMachine failures onto
// the durable parent that Machine Health Check does not delete. It never writes
// NutanixMachine or Machine objects, and it does not write their status.
type NutanixMachineFailureAnnotationReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	controllerConfig *ControllerConfig
	tombstones       annotationTombstones
}

type annotationTombstones struct {
	mu    sync.Mutex
	items map[types.NamespacedName]*infrav1.NutanixMachine
}

func (c *annotationTombstones) store(nm *infrav1.NutanixMachine) {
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

func (c *annotationTombstones) take(key types.NamespacedName) *infrav1.NutanixMachine {
	c.mu.Lock()
	defer c.mu.Unlock()
	nm := c.items[key]
	delete(c.items, key)
	return nm
}

func (c *annotationTombstones) forget(key types.NamespacedName) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.items, key)
}

// NewNutanixMachineFailureAnnotationReconciler constructs the annotation controller.
func NewNutanixMachineFailureAnnotationReconciler(c client.Client, scheme *runtime.Scheme, copts ...ControllerConfigOpts) (*NutanixMachineFailureAnnotationReconciler, error) {
	controllerConf := &ControllerConfig{}
	for _, opt := range copts {
		if err := opt(controllerConf); err != nil {
			return nil, err
		}
	}
	return &NutanixMachineFailureAnnotationReconciler{
		Client:           c,
		Scheme:           scheme,
		controllerConfig: controllerConf,
	}, nil
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixmachines,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machinesets,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machinedeployments,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=kubeadmcontrolplanes,verbs=get;list;watch;patch

// SetupWithManager registers the controller.
func (r *NutanixMachineFailureAnnotationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	copts := controller.Options{
		MaxConcurrentReconciles: r.controllerConfig.MaxConcurrentReconciles,
		RateLimiter:             r.controllerConfig.RateLimiter,
		SkipNameValidation:      ptr.To(r.controllerConfig.SkipNameValidation),
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("nutanixmachinefailure-annotation-controller").
		Watches(&infrav1.NutanixMachine{}, r.eventHandler()).
		WithOptions(copts).
		Complete(r)
}

func (r *NutanixMachineFailureAnnotationReconciler) eventHandler() handler.TypedEventHandler[client.Object, reconcile.Request] {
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

// Reconcile copies a failure onto the parent annotation, or marks that entry
// retained when the NutanixMachine has been deleted.
func (r *NutanixMachineFailureAnnotationReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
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

func (r *NutanixMachineFailureAnnotationReconciler) reconcileDeleted(ctx context.Context, key types.NamespacedName) (reconcile.Result, error) {
	tomb := r.tombstones.take(key)
	if tomb == nil {
		return reconcile.Result{}, nil
	}
	obs := failurepropagation.Observe(tomb, true)
	if !obs.Record {
		return r.markNameDeleted(ctx, tomb)
	}
	return reconcile.Result{}, r.apply(ctx, tomb, obs)
}

func (r *NutanixMachineFailureAnnotationReconciler) reconcileLive(ctx context.Context, nm *infrav1.NutanixMachine) (reconcile.Result, error) {
	deleted := !nm.DeletionTimestamp.IsZero()
	obs := failurepropagation.Observe(nm, deleted)
	switch {
	case obs.Record:
		if err := r.apply(ctx, nm, obs); err != nil {
			return reconcile.Result{}, err
		}
	case obs.Recovered:
		if err := r.markRecovered(ctx, nm); err != nil {
			return reconcile.Result{}, err
		}
	}
	return reconcile.Result{}, nil
}

func (r *NutanixMachineFailureAnnotationReconciler) apply(ctx context.Context, nm *infrav1.NutanixMachine, obs failurepropagation.Observation) error {
	parents := r.resolveParents(ctx, nm)
	parent, err := r.parentObject(ctx, nm.Namespace, parents)
	if err != nil {
		return err
	}
	if parent == nil {
		ctrl.LoggerFrom(ctx).Info("no durable parent for NutanixMachine failure yet", "nutanixMachine", client.ObjectKeyFromObject(nm))
		return nil
	}
	record := failurepropagation.FailureRecord{Spec: annotationSpec(nm, parents), Status: obs.Status}
	return r.upsert(ctx, parent, record)
}

func (r *NutanixMachineFailureAnnotationReconciler) upsert(ctx context.Context, parent client.Object, record failurepropagation.FailureRecord) error {
	key := client.ObjectKeyFromObject(parent)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(current)
		doc.Records = upsertFailureRecord(doc.Records, record, metav1.Now())
		markOtherUIDs(doc.Records, record.Spec.NutanixMachineRef.Name, record.Spec.NutanixMachineRef.UID)
		doc.Records = pruneFailureRecords(doc.Records)
		return r.writeDocument(ctx, current, doc)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) markRecovered(ctx context.Context, nm *infrav1.NutanixMachine) error {
	parents := r.resolveParents(ctx, nm)
	parent, err := r.parentObject(ctx, nm.Namespace, parents)
	if err != nil || parent == nil {
		return err
	}
	key := client.ObjectKeyFromObject(parent)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(current)
		if !markUID(doc.Records, nm.UID, func(status *failurepropagation.NutanixMachineFailureStatus) bool {
			if status.Recovered {
				return false
			}
			now := metav1.Now()
			status.Recovered = true
			status.RecoveredTime = &now
			return true
		}) {
			return nil
		}
		return r.writeDocument(ctx, current, doc)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) markNameDeleted(ctx context.Context, nm *infrav1.NutanixMachine) (reconcile.Result, error) {
	parents := r.resolveParents(ctx, nm)
	parent, err := r.parentObject(ctx, nm.Namespace, parents)
	if err != nil || parent == nil {
		return reconcile.Result{}, err
	}
	key := client.ObjectKeyFromObject(parent)
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(current)
		if !markName(doc.Records, nm.Name) {
			return nil
		}
		return r.writeDocument(ctx, current, doc)
	})
	return reconcile.Result{}, err
}

func (r *NutanixMachineFailureAnnotationReconciler) freshParent(ctx context.Context, sample client.Object, key types.NamespacedName) (client.Object, error) {
	current := sample.DeepCopyObject().(client.Object)
	if err := r.Get(ctx, key, current); err != nil {
		return nil, err
	}
	return current, nil
}

func (r *NutanixMachineFailureAnnotationReconciler) writeDocument(ctx context.Context, parent client.Object, doc failurepropagation.FailureDocument) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode failure annotation: %w", err)
	}
	annotations := parent.GetAnnotations()
	if annotations[failurepropagation.AnnotationKey] == string(raw) {
		return nil
	}
	base := parent.DeepCopyObject().(client.Object)
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[failurepropagation.AnnotationKey] = string(raw)
	parent.SetAnnotations(annotations)
	if err := r.Patch(ctx, parent, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch failure annotation on %s %s: %w", parent.GetObjectKind().GroupVersionKind().Kind, client.ObjectKeyFromObject(parent), err)
	}
	ctrl.LoggerFrom(ctx).Info("preserved NutanixMachine failure on parent",
		"parent", client.ObjectKeyFromObject(parent),
		"records", len(doc.Records),
	)
	return nil
}

func (r *NutanixMachineFailureAnnotationReconciler) parentObject(ctx context.Context, namespace string, parents annotationParents) (client.Object, error) {
	if parents.DeploymentName != "" {
		md := &capiv1beta2.MachineDeployment{}
		err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: parents.DeploymentName}, md)
		if err == nil {
			return md, nil
		}
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		return nil, fmt.Errorf("MachineDeployment %s/%s is not available yet", namespace, parents.DeploymentName)
	}
	if parents.ControlPlaneName != "" {
		obj, err := r.kubeadmControlPlane(ctx, namespace, parents.ControlPlaneName)
		if err == nil {
			return obj, nil
		}
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		return nil, fmt.Errorf("KubeadmControlPlane %s/%s is not available yet", namespace, parents.ControlPlaneName)
	}
	if parents.ClusterName == "" {
		return nil, nil
	}
	cluster := &capiv1beta2.Cluster{}
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: parents.ClusterName}, cluster)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("Cluster %s/%s is not available yet", namespace, parents.ClusterName)
	}
	if err != nil {
		return nil, err
	}
	return cluster, nil
}

func (r *NutanixMachineFailureAnnotationReconciler) kubeadmControlPlane(ctx context.Context, namespace, name string) (client.Object, error) {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(kubeadmControlPlaneGroup + "/" + kubeadmControlPlaneVersion)
	obj.SetKind(kubeadmControlPlaneKind)
	obj.SetName(name)
	obj.SetNamespace(namespace)
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

type annotationParents struct {
	ClusterName        string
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

func (r *NutanixMachineFailureAnnotationReconciler) resolveParents(ctx context.Context, nm *infrav1.NutanixMachine) annotationParents {
	parents := annotationParents{ClusterName: annotationLabel(nm, capiv1beta2.ClusterNameLabel)}
	parents.DeploymentName = annotationLabel(nm, capiv1beta2.MachineDeploymentNameLabel)
	parents.ControlPlaneName = annotationLabel(nm, capiv1beta2.MachineControlPlaneNameLabel)
	machine := r.machineFromOwner(ctx, nm)
	if machine == nil {
		return parents
	}
	parents.MachineName = machine.Name
	parents.MachineUID = machine.UID
	r.fillOwners(ctx, nm.Namespace, machine.OwnerReferences, &parents)
	return parents
}

func (r *NutanixMachineFailureAnnotationReconciler) machineFromOwner(ctx context.Context, nm *infrav1.NutanixMachine) *capiv1beta2.Machine {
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

func (r *NutanixMachineFailureAnnotationReconciler) fillOwners(ctx context.Context, namespace string, refs []metav1.OwnerReference, parents *annotationParents) {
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

func annotationSpec(nm *infrav1.NutanixMachine, parents annotationParents) failurepropagation.NutanixMachineFailureSpec {
	spec := failurepropagation.NutanixMachineFailureSpec{
		ClusterName:       parents.ClusterName,
		NutanixMachineRef: failurepropagation.FailureObjectRef{Name: nm.Name, UID: nm.UID},
	}
	if parents.MachineName != "" {
		spec.MachineRef = &failurepropagation.FailureObjectRef{Name: parents.MachineName, UID: parents.MachineUID}
	}
	if parents.MachineSetName != "" {
		spec.MachineSetRef = &failurepropagation.FailureObjectRef{Name: parents.MachineSetName, UID: parents.MachineSetUID}
	}
	if parents.DeploymentName != "" {
		spec.MachineDeploymentRef = &failurepropagation.FailureObjectRef{Name: parents.DeploymentName, UID: parents.DeploymentUID}
	}
	if parents.ControlPlaneName != "" {
		spec.ControlPlaneRef = &failurepropagation.FailureObjectRef{
			Name: parents.ControlPlaneName, UID: parents.ControlPlaneUID,
			Kind: parents.ControlPlaneKind, APIVersion: parents.ControlPlaneAPIVer,
		}
	}
	return spec
}

func decodeFailureDocument(obj client.Object) failurepropagation.FailureDocument {
	raw := obj.GetAnnotations()[failurepropagation.AnnotationKey]
	if raw == "" {
		return failurepropagation.FailureDocument{}
	}
	var doc failurepropagation.FailureDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return failurepropagation.FailureDocument{}
	}
	return doc
}

func upsertFailureRecord(records []failurepropagation.FailureRecord, incoming failurepropagation.FailureRecord, now metav1.Time) []failurepropagation.FailureRecord {
	for i := range records {
		if records[i].Spec.NutanixMachineRef.UID != incoming.Spec.NutanixMachineRef.UID {
			continue
		}
		records[i].Spec = mergeAnnotationSpec(records[i].Spec, incoming.Spec)
		status, _ := mergeAnnotationStatus(records[i].Status, incoming.Status, now)
		records[i].Status = status
		return records
	}
	status, _ := mergeAnnotationStatus(failurepropagation.NutanixMachineFailureStatus{}, incoming.Status, now)
	incoming.Status = status
	return append(records, incoming)
}

func mergeAnnotationSpec(previous, desired failurepropagation.NutanixMachineFailureSpec) failurepropagation.NutanixMachineFailureSpec {
	if desired.ClusterName == "" {
		desired.ClusterName = previous.ClusterName
	}
	desired.MachineRef = mergeAnnotationRef(previous.MachineRef, desired.MachineRef)
	desired.MachineSetRef = mergeAnnotationRef(previous.MachineSetRef, desired.MachineSetRef)
	desired.MachineDeploymentRef = mergeAnnotationRef(previous.MachineDeploymentRef, desired.MachineDeploymentRef)
	desired.ControlPlaneRef = mergeAnnotationRef(previous.ControlPlaneRef, desired.ControlPlaneRef)
	return desired
}

func mergeAnnotationRef(previous, desired *failurepropagation.FailureObjectRef) *failurepropagation.FailureObjectRef {
	if desired == nil {
		return previous
	}
	if previous == nil {
		return desired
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

func mergeAnnotationStatus(previous, observed failurepropagation.NutanixMachineFailureStatus, now metav1.Time) (failurepropagation.NutanixMachineFailureStatus, bool) {
	merged := observed
	if previous.FirstObservedTime.IsZero() {
		merged.FirstObservedTime = now
		merged.ObservationCount = 1
	} else {
		merged.FirstObservedTime = previous.FirstObservedTime
		merged.ObservationCount = previous.ObservationCount
		if !annotationDetailsEqual(previous, observed) {
			merged.ObservationCount++
		}
	}
	if annotationDetailsEqual(previous, observed) && !previous.LastObservedTime.IsZero() {
		merged.LastObservedTime = previous.LastObservedTime
	} else {
		merged.LastObservedTime = now
	}
	merged.Recovered = false
	merged.RecoveredTime = nil
	if previous.MachineDeleted || observed.MachineDeleted {
		merged.MachineDeleted = true
		if previous.MachineDeletedTime != nil {
			merged.MachineDeletedTime = previous.MachineDeletedTime
		} else {
			merged.MachineDeletedTime = &now
		}
	}
	merged.FailurePresentAtDeletion = previous.FailurePresentAtDeletion || observed.FailurePresentAtDeletion
	return merged, !equality.Semantic.DeepEqual(previous, merged)
}

func annotationDetailsEqual(a, b failurepropagation.NutanixMachineFailureStatus) bool {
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

func markUID(records []failurepropagation.FailureRecord, uid types.UID, update func(*failurepropagation.NutanixMachineFailureStatus) bool) bool {
	changed := false
	for i := range records {
		if records[i].Spec.NutanixMachineRef.UID != uid {
			continue
		}
		if update(&records[i].Status) {
			changed = true
		}
	}
	return changed
}

func markOtherUIDs(records []failurepropagation.FailureRecord, name string, uid types.UID) {
	now := metav1.Now()
	for i := range records {
		ref := records[i].Spec.NutanixMachineRef
		if ref.Name != name || ref.UID == uid || records[i].Status.MachineDeleted {
			continue
		}
		records[i].Status.MachineDeleted = true
		records[i].Status.MachineDeletedTime = &now
		if !records[i].Status.Recovered && (records[i].Status.FailureReason != "" || records[i].Status.FailureMessage != "") {
			records[i].Status.FailurePresentAtDeletion = true
		}
	}
}

func markName(records []failurepropagation.FailureRecord, name string) bool {
	now := metav1.Now()
	changed := false
	for i := range records {
		if records[i].Spec.NutanixMachineRef.Name != name || records[i].Status.MachineDeleted {
			continue
		}
		records[i].Status.MachineDeleted = true
		records[i].Status.MachineDeletedTime = &now
		if !records[i].Status.Recovered && (records[i].Status.FailureReason != "" || records[i].Status.FailureMessage != "") {
			records[i].Status.FailurePresentAtDeletion = true
		}
		changed = true
	}
	return changed
}

func pruneFailureRecords(records []failurepropagation.FailureRecord) []failurepropagation.FailureRecord {
	excess := len(records) - failurepropagation.MaxAnnotationRecords
	if excess <= 0 {
		return records
	}
	deleted := make([]int, 0, len(records))
	for i := range records {
		if records[i].Status.MachineDeleted {
			deleted = append(deleted, i)
		}
	}
	for i := 1; i < len(deleted); i++ {
		for j := i; j > 0; j-- {
			if !annotationRecordTime(records[deleted[j]]).Before(annotationRecordTime(records[deleted[j-1]])) {
				break
			}
			deleted[j], deleted[j-1] = deleted[j-1], deleted[j]
		}
	}
	if excess > len(deleted) {
		excess = len(deleted)
	}
	drop := map[int]struct{}{}
	for i := 0; i < excess; i++ {
		drop[deleted[i]] = struct{}{}
	}
	kept := make([]failurepropagation.FailureRecord, 0, len(records)-len(drop))
	for i := range records {
		if _, ok := drop[i]; ok {
			continue
		}
		kept = append(kept, records[i])
	}
	return kept
}

func annotationRecordTime(record failurepropagation.FailureRecord) time.Time {
	if record.Status.MachineDeletedTime != nil && !record.Status.MachineDeletedTime.IsZero() {
		return record.Status.MachineDeletedTime.Time
	}
	if !record.Status.LastObservedTime.IsZero() {
		return record.Status.LastObservedTime.Time
	}
	return record.Status.FirstObservedTime.Time
}

func annotationLabel(nm *infrav1.NutanixMachine, key string) string {
	if nm.Labels == nil {
		return ""
	}
	return nm.Labels[key]
}
