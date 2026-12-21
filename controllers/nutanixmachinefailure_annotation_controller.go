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
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/failurepropagation"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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
	// APIReader reads NutanixMachine directly. The cache list used by the sweep
	// can lag a create, and marking that UID deleted would drop a live failure.
	APIReader        client.Reader
	Scheme           *runtime.Scheme
	controllerConfig *ControllerConfig
	tombstones       annotationTombstones
}

// errDurableParentNotReady means the delete path has nowhere to write yet.
// A live reconcile still returns it so the work queue retries. A delete
// reconcile treats it as terminal, because the Cluster can be gone for good.
var errDurableParentNotReady = errors.New("durable parent is not ready")

type annotationTombstones struct {
	mu    sync.Mutex
	items map[types.NamespacedName][]*infrav1.NutanixMachine
}

func (c *annotationTombstones) store(nm *infrav1.NutanixMachine) {
	if nm == nil || nm.Name == "" {
		return
	}
	copyNM := nm.DeepCopy()
	key := client.ObjectKeyFromObject(nm)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[types.NamespacedName][]*infrav1.NutanixMachine)
	}
	list := c.items[key]
	if copyNM.UID != "" {
		for i, existing := range list {
			if existing.UID == copyNM.UID {
				list[i] = copyNM
				c.items[key] = list
				return
			}
		}
	}
	c.items[key] = append(list, copyNM)
}

func (c *annotationTombstones) pending(key types.NamespacedName) []*infrav1.NutanixMachine {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*infrav1.NutanixMachine, 0, len(c.items[key]))
	for _, nm := range c.items[key] {
		out = append(out, nm.DeepCopy())
	}
	return out
}

func (c *annotationTombstones) forget(key types.NamespacedName, uid types.UID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	list := c.items[key]
	kept := make([]*infrav1.NutanixMachine, 0, len(list))
	removed := false
	for _, nm := range list {
		if !removed && nm.UID == uid {
			removed = true
			continue
		}
		kept = append(kept, nm)
	}
	if len(kept) == 0 {
		delete(c.items, key)
		return
	}
	c.items[key] = kept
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
	if err := r.flushOtherUIDs(ctx, nm); err != nil {
		return reconcile.Result{}, err
	}
	if err := r.sweepParent(ctx, nm); err != nil {
		return reconcile.Result{}, err
	}
	return r.reconcileLive(ctx, nm)
}

func (r *NutanixMachineFailureAnnotationReconciler) reconcileDeleted(ctx context.Context, key types.NamespacedName) (reconcile.Result, error) {
	pending := r.tombstones.pending(key)
	if len(pending) == 0 {
		return reconcile.Result{}, nil
	}
	var firstErr error
	for _, tomb := range pending {
		if err := r.persistDeleted(ctx, tomb); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		r.tombstones.forget(key, tomb.UID)
	}
	return reconcile.Result{}, firstErr
}

func (r *NutanixMachineFailureAnnotationReconciler) flushOtherUIDs(ctx context.Context, live *infrav1.NutanixMachine) error {
	key := client.ObjectKeyFromObject(live)
	for _, tomb := range r.tombstones.pending(key) {
		if tomb.UID == live.UID {
			continue
		}
		if tomb.UID == "" {
			// A name-only delete event has no UID. Mark every other UID of this
			// name on every durable parent, so a record left on Cluster is not
			// skipped when the replacement now resolves to a MachineDeployment.
			if err := r.markOtherUIDsOnNamespaceParents(ctx, live); err != nil {
				return err
			}
			r.tombstones.forget(key, "")
			continue
		}
		if err := r.persistDeleted(ctx, tomb); err != nil {
			return err
		}
		r.tombstones.forget(key, tomb.UID)
	}
	return nil
}

func (r *NutanixMachineFailureAnnotationReconciler) markOtherUIDsOnParent(ctx context.Context, parent client.Object, name string, uid types.UID) error {
	key := client.ObjectKeyFromObject(parent)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(ctx, current)
		if !markOtherUIDs(doc.Records, name, uid) {
			return nil
		}
		return r.writeDocument(ctx, current, doc)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) markOtherUIDsOnNamespaceParents(ctx context.Context, live *infrav1.NutanixMachine) error {
	return r.eachDurableParent(ctx, live.Namespace, func(obj client.Object) error {
		return r.markOtherUIDsOnParent(ctx, obj, live.Name, live.UID)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) persistDeleted(ctx context.Context, nm *infrav1.NutanixMachine) error {
	obs := failurepropagation.Observe(nm, true)
	if obs.Record {
		if err := r.apply(ctx, nm, obs); err != nil {
			if errors.Is(err, errDurableParentNotReady) {
				ctrl.LoggerFrom(ctx).Info("dropped NutanixMachine failure tombstone because no durable parent remains",
					"nutanixMachine", client.ObjectKeyFromObject(nm))
				return nil
			}
			return err
		}
	}
	if nm.UID != "" {
		// Mark this UID only. markName would also flag a live replacement that
		// reused the name and already has its own record.
		return r.markUIDDeletedOnNamespaceParents(ctx, nm)
	}
	_, err := r.markNameDeleted(ctx, nm)
	return err
}

// sweepParent marks annotation records whose NutanixMachine UID is no longer
// present. Tombstones are in-memory, so a leader change would otherwise leave
// machineDeleted false for the rest of the parent's life. A live observation
// clears the bit again if the UID is still running.
func (r *NutanixMachineFailureAnnotationReconciler) sweepParent(ctx context.Context, nm *infrav1.NutanixMachine) error {
	live, err := r.liveUIDs(ctx, nm.Namespace)
	if err != nil {
		return err
	}
	// Sweep every durable parent. A fallback copy on Cluster is not the parent
	// resolved once the MachineDeployment exists, and a restart drops the
	// tombstone that would otherwise have updated it.
	return r.eachDurableParent(ctx, nm.Namespace, func(obj client.Object) error {
		return r.markAbsentOnParent(ctx, obj, live)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) markAbsentOnParent(ctx context.Context, parent client.Object, live map[types.UID]struct{}) error {
	if parent.GetAnnotations()[failurepropagation.AnnotationKey] == "" {
		return nil
	}
	// The list already has the annotation. GET the parent only when a UID would
	// change. A UID missing from the cache list is read directly first, so a
	// machine created between the list and this write is not marked deleted.
	listed := decodeFailureDocument(ctx, parent)
	confirmed, err := r.withConfirmedLive(ctx, parent.GetNamespace(), listed.Records, live)
	if err != nil {
		return err
	}
	if !markAbsentUIDs(listed.Records, confirmed) {
		return nil
	}
	key := client.ObjectKeyFromObject(parent)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(ctx, current)
		confirmed, err := r.withConfirmedLive(ctx, parent.GetNamespace(), doc.Records, live)
		if err != nil {
			return err
		}
		if !markAbsentUIDs(doc.Records, confirmed) {
			return nil
		}
		doc.Records = pruneFailureRecords(doc.Records)
		return r.writeDocument(ctx, current, doc)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) dropUIDFromOtherParents(ctx context.Context, namespace string, keep client.Object, uid types.UID) error {
	if uid == "" {
		return nil
	}
	return r.eachDurableParent(ctx, namespace, func(obj client.Object) error {
		if sameObject(obj, keep) {
			return nil
		}
		return r.removeUIDFromParent(ctx, obj, uid)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) removeUIDFromParent(ctx context.Context, parent client.Object, uid types.UID) error {
	// The list copy can lag the watch. This cleanup often runs once, in the
	// same reconcile that just stored the UID on the resolved parent, so a
	// missing annotation here is not proof that the parent has no record.
	key := client.ObjectKeyFromObject(parent)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(ctx, current)
		kept := make([]failurepropagation.FailureRecord, 0, len(doc.Records))
		removed := false
		for i := range doc.Records {
			if doc.Records[i].Spec.NutanixMachineRef.UID == uid {
				removed = true
				continue
			}
			kept = append(kept, doc.Records[i])
		}
		if !removed {
			return nil
		}
		doc.Records = kept
		return r.writeDocument(ctx, current, doc)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) eachDurableParent(ctx context.Context, namespace string, fn func(client.Object) error) error {
	mdList := &capiv1beta2.MachineDeploymentList{}
	if err := r.List(ctx, mdList, client.InNamespace(namespace)); err != nil {
		return err
	}
	for i := range mdList.Items {
		if err := fn(&mdList.Items[i]); err != nil {
			return err
		}
	}
	clusterList := &capiv1beta2.ClusterList{}
	if err := r.List(ctx, clusterList, client.InNamespace(namespace)); err != nil {
		return err
	}
	for i := range clusterList.Items {
		if err := fn(&clusterList.Items[i]); err != nil {
			return err
		}
	}
	kcpList := &unstructured.UnstructuredList{}
	kcpList.SetAPIVersion(kubeadmControlPlaneGroup + "/" + kubeadmControlPlaneVersion)
	kcpList.SetKind(kubeadmControlPlaneKind + "List")
	if err := r.List(ctx, kcpList, client.InNamespace(namespace)); err != nil {
		if missingAPIError(err) {
			return nil
		}
		return err
	}
	for i := range kcpList.Items {
		if err := fn(&kcpList.Items[i]); err != nil {
			return err
		}
	}
	return nil
}

func (r *NutanixMachineFailureAnnotationReconciler) withConfirmedLive(ctx context.Context, namespace string, records []failurepropagation.FailureRecord, live map[types.UID]struct{}) (map[types.UID]struct{}, error) {
	confirmed := live
	copied := false
	for i := range records {
		ref := records[i].Spec.NutanixMachineRef
		if records[i].Status.MachineDeleted || ref.UID == "" || ref.Name == "" {
			continue
		}
		if _, ok := confirmed[ref.UID]; ok {
			continue
		}
		still, err := r.nutanixMachineLive(ctx, namespace, ref.Name, ref.UID)
		if err != nil {
			return nil, err
		}
		if !still {
			continue
		}
		if !copied {
			confirmed = make(map[types.UID]struct{}, len(live)+1)
			for uid := range live {
				confirmed[uid] = struct{}{}
			}
			copied = true
		}
		confirmed[ref.UID] = struct{}{}
	}
	return confirmed, nil
}

func (r *NutanixMachineFailureAnnotationReconciler) nutanixMachineLive(ctx context.Context, namespace, name string, uid types.UID) (bool, error) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	nm := &infrav1.NutanixMachine{}
	err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, nm)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if nm.UID != uid || !nm.DeletionTimestamp.IsZero() {
		return false, nil
	}
	return true, nil
}

func (r *NutanixMachineFailureAnnotationReconciler) liveUIDs(ctx context.Context, namespace string) (map[types.UID]struct{}, error) {
	list := &infrav1.NutanixMachineList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	live := make(map[types.UID]struct{}, len(list.Items))
	for i := range list.Items {
		if !list.Items[i].DeletionTimestamp.IsZero() {
			continue
		}
		live[list.Items[i].UID] = struct{}{}
	}
	return live, nil
}

func (r *NutanixMachineFailureAnnotationReconciler) markUIDDeletedOnNamespaceParents(ctx context.Context, nm *infrav1.NutanixMachine) error {
	return r.eachDurableParent(ctx, nm.Namespace, func(obj client.Object) error {
		return r.markUIDDeletedOnParent(ctx, obj, nm.UID)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) markUIDDeletedOnParent(ctx context.Context, parent client.Object, uid types.UID) error {
	key := client.ObjectKeyFromObject(parent)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(ctx, current)
		if !markUID(doc.Records, uid, func(status *failurepropagation.NutanixMachineFailureStatus) bool {
			if status.MachineDeleted {
				return false
			}
			now := metav1.Now()
			status.MachineDeleted = true
			status.MachineDeletedTime = &now
			if !status.Recovered && (status.FailureReason != "" || status.FailureMessage != "") {
				status.FailurePresentAtDeletion = true
			}
			return true
		}) {
			return nil
		}
		return r.writeDocument(ctx, current, doc)
	})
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
		if obs.Status.MachineDeleted {
			found, scanErr := r.markNameOnNamespaceParents(ctx, nm)
			if scanErr != nil {
				return scanErr
			}
			if found || sparseTombstone(nm) {
				return nil
			}
		}
		return fmt.Errorf("no durable parent for NutanixMachine %s yet: %w", client.ObjectKeyFromObject(nm), errDurableParentNotReady)
	}
	record := failurepropagation.FailureRecord{Spec: annotationSpec(nm, parents), Status: obs.Status}
	if err := r.upsert(ctx, parent, record); err != nil {
		return err
	}
	// upsert succeeds even when the size budget drops this UID. A fallback copy
	// is the only remaining copy in that case, so leave it until the resolved
	// parent document actually contains the UID.
	if !r.parentHasUID(ctx, parent, record.Spec.NutanixMachineRef.UID) {
		return nil
	}
	return r.dropUIDFromOtherParents(ctx, nm.Namespace, parent, record.Spec.NutanixMachineRef.UID)
}

func (r *NutanixMachineFailureAnnotationReconciler) parentHasUID(ctx context.Context, parent client.Object, uid types.UID) bool {
	if uid == "" {
		return false
	}
	current, err := r.freshParent(ctx, parent, client.ObjectKeyFromObject(parent))
	if err != nil {
		return false
	}
	return recordsHaveUID(decodeFailureDocument(ctx, current), uid)
}

func (r *NutanixMachineFailureAnnotationReconciler) upsert(ctx context.Context, parent client.Object, record failurepropagation.FailureRecord) error {
	key := client.ObjectKeyFromObject(parent)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(ctx, current)
		doc.Records = upsertFailureRecord(doc.Records, record, metav1.Now())
		// A deleted observation must not flag other UIDs. The live replacement
		// can already have a record, and this write would mark that one deleted.
		if !record.Status.MachineDeleted {
			markOtherUIDs(doc.Records, record.Spec.NutanixMachineRef.Name, record.Spec.NutanixMachineRef.UID)
		}
		doc.Records = pruneFailureRecords(doc.Records)
		return r.writeDocument(ctx, current, doc)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) markRecovered(ctx context.Context, nm *infrav1.NutanixMachine) error {
	// A Cluster copy written before the MachineDeployment existed is not the
	// resolved parent. Read every parent; the list can lag a copy written
	// moments earlier.
	return r.eachDurableParent(ctx, nm.Namespace, func(obj client.Object) error {
		return r.markRecoveredOnParent(ctx, obj, nm.UID)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) markRecoveredOnParent(ctx context.Context, parent client.Object, uid types.UID) error {
	key := client.ObjectKeyFromObject(parent)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(ctx, current)
		if !markUID(doc.Records, uid, func(status *failurepropagation.NutanixMachineFailureStatus) bool {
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
	if err != nil {
		return reconcile.Result{}, err
	}
	if parent == nil {
		_, scanErr := r.markNameOnNamespaceParents(ctx, nm)
		return reconcile.Result{}, scanErr
	}
	return reconcile.Result{}, r.markNameOnParent(ctx, parent, nm.Name)
}

func (r *NutanixMachineFailureAnnotationReconciler) markNameOnParent(ctx context.Context, parent client.Object, name string) error {
	key := client.ObjectKeyFromObject(parent)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := r.freshParent(ctx, parent, key)
		if err != nil {
			return err
		}
		doc := decodeFailureDocument(ctx, current)
		if !markName(doc.Records, name) {
			return nil
		}
		return r.writeDocument(ctx, current, doc)
	})
}

func (r *NutanixMachineFailureAnnotationReconciler) markNameOnNamespaceParents(ctx context.Context, nm *infrav1.NutanixMachine) (bool, error) {
	found := false
	err := r.eachDurableParent(ctx, nm.Namespace, func(obj client.Object) error {
		hit, markErr := r.markNameIfPresent(ctx, obj, nm.Name)
		found = found || hit
		return markErr
	})
	return found, err
}

func (r *NutanixMachineFailureAnnotationReconciler) markNameIfPresent(ctx context.Context, obj client.Object, name string) (bool, error) {
	current, err := r.freshParent(ctx, obj, client.ObjectKeyFromObject(obj))
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !recordsHaveName(decodeFailureDocument(ctx, current), name) {
		return false, nil
	}
	return true, r.markNameOnParent(ctx, current, name)
}

func (r *NutanixMachineFailureAnnotationReconciler) freshParent(ctx context.Context, sample client.Object, key types.NamespacedName) (client.Object, error) {
	current := sample.DeepCopyObject().(client.Object)
	// The cache can lag a patch this controller just made. parentHasUID would
	// then skip removal of the fallback copy, and nothing would retry it.
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	if err := reader.Get(ctx, key, current); err != nil {
		return nil, err
	}
	return current, nil
}

func (r *NutanixMachineFailureAnnotationReconciler) writeDocument(ctx context.Context, parent client.Object, doc failurepropagation.FailureDocument) error {
	budget := failurepropagation.AnnotationBudget(parent.GetAnnotations())
	stored := decodeFailureDocument(ctx, parent)
	fitted, dropped := failurepropagation.FitRecordsWithin(doc.Records, budget, stored.Records)
	for _, record := range dropped {
		ctrl.LoggerFrom(ctx).Info("dropped NutanixMachine failure record to fit the annotation size budget",
			"parent", client.ObjectKeyFromObject(parent),
			"nutanixMachine", record.Spec.NutanixMachineRef.Name,
			"uid", record.Spec.NutanixMachineRef.UID,
			"budgetBytes", budget,
		)
	}
	doc.Records = fitted
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode failure annotation: %w", err)
	}
	if len(raw) > budget {
		ctrl.LoggerFrom(ctx).Info("kept the stored failure annotation; the next drop would erase the last stored record",
			"parent", client.ObjectKeyFromObject(parent),
			"budgetBytes", budget,
			"bytes", len(raw),
		)
		return nil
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
	// MergeFrom omits resourceVersion, so two machines patching the same parent
	// would each replace the whole annotation and drop the other's record.
	if err := r.Patch(ctx, parent, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("patch failure annotation on %s %s: %w", parent.GetObjectKind().GroupVersionKind().Kind, client.ObjectKeyFromObject(parent), err)
	}
	ctrl.LoggerFrom(ctx).Info("preserved NutanixMachine failure on parent",
		"parent", client.ObjectKeyFromObject(parent),
		"records", len(doc.Records),
	)
	return nil
}

func (r *NutanixMachineFailureAnnotationReconciler) parentObject(ctx context.Context, namespace string, parents annotationParents) (client.Object, error) {
	log := ctrl.LoggerFrom(ctx)
	if parents.DeploymentName != "" {
		md := &capiv1beta2.MachineDeployment{}
		err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: parents.DeploymentName}, md)
		if err == nil {
			return md, nil
		}
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		log.V(4).Info("MachineDeployment not found, falling back to a more durable parent",
			"machineDeployment", types.NamespacedName{Namespace: namespace, Name: parents.DeploymentName})
	}
	if parents.ControlPlaneName != "" && parents.lookupKubeadmControlPlane() {
		obj, err := r.kubeadmControlPlane(ctx, namespace, parents.ControlPlaneName)
		if err == nil {
			return obj, nil
		}
		if !apierrors.IsNotFound(err) && !missingAPIError(err) {
			return nil, err
		}
		log.V(4).Info("KubeadmControlPlane unavailable, falling back to Cluster",
			"kubeadmControlPlane", types.NamespacedName{Namespace: namespace, Name: parents.ControlPlaneName})
	}
	if parents.ClusterName == "" {
		return nil, nil
	}
	cluster := &capiv1beta2.Cluster{}
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: parents.ClusterName}, cluster)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("cluster %s/%s is not available yet: %w", namespace, parents.ClusterName, errDurableParentNotReady)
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

func (p annotationParents) lookupKubeadmControlPlane() bool {
	return p.ControlPlaneKind == "" || p.ControlPlaneKind == kubeadmControlPlaneKind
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

func decodeFailureDocument(ctx context.Context, obj client.Object) failurepropagation.FailureDocument {
	raw := obj.GetAnnotations()[failurepropagation.AnnotationKey]
	if raw == "" {
		return failurepropagation.FailureDocument{}
	}
	var doc failurepropagation.FailureDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "ignoring invalid NutanixMachine failure annotation; the next write replaces it",
			"parent", client.ObjectKeyFromObject(obj))
		return failurepropagation.FailureDocument{}
	}
	return doc
}

func sameObject(a, b client.Object) bool {
	return a.GetNamespace() == b.GetNamespace() && a.GetName() == b.GetName() && objectKind(a) == objectKind(b)
}

func objectKind(obj client.Object) string {
	if gvk := obj.GetObjectKind().GroupVersionKind(); gvk.Kind != "" {
		return gvk.Kind
	}
	switch obj.(type) {
	case *capiv1beta2.MachineDeployment:
		return "MachineDeployment"
	case *capiv1beta2.Cluster:
		return "Cluster"
	default:
		return fmt.Sprintf("%T", obj)
	}
}

func upsertFailureRecord(records []failurepropagation.FailureRecord, incoming failurepropagation.FailureRecord, now metav1.Time) []failurepropagation.FailureRecord {
	for i := range records {
		if records[i].Spec.NutanixMachineRef.UID != incoming.Spec.NutanixMachineRef.UID {
			continue
		}
		records[i].Spec = mergeAnnotationSpec(records[i].Spec, incoming.Spec)
		status := mergeAnnotationStatus(records[i].Status, incoming.Status, now)
		records[i].Status = status
		return records
	}
	status := mergeAnnotationStatus(failurepropagation.NutanixMachineFailureStatus{}, incoming.Status, now)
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

func mergeAnnotationStatus(previous, observed failurepropagation.NutanixMachineFailureStatus, now metav1.Time) failurepropagation.NutanixMachineFailureStatus {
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
	if observed.MachineDeleted {
		merged.MachineDeleted = true
		if previous.MachineDeletedTime != nil {
			merged.MachineDeletedTime = previous.MachineDeletedTime
		} else {
			merged.MachineDeletedTime = &now
		}
		merged.FailurePresentAtDeletion = previous.FailurePresentAtDeletion || observed.FailurePresentAtDeletion
	} else {
		// The UID is live. A tombstone write may have flagged it while a
		// replacement record already existed; the next live observation clears that.
		merged.MachineDeleted = false
		merged.MachineDeletedTime = nil
		merged.FailurePresentAtDeletion = false
	}
	return merged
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

func markOtherUIDs(records []failurepropagation.FailureRecord, name string, uid types.UID) bool {
	now := metav1.Now()
	changed := false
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
		changed = true
	}
	return changed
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
	deleted := make([]int, 0, len(records))
	for i := range records {
		if records[i].Status.MachineDeleted {
			deleted = append(deleted, i)
		}
	}
	// The cap applies to deleted history only. Live failures are still on
	// their NutanixMachines and must not push that history out.
	excess := len(deleted) - failurepropagation.MaxAnnotationRecords
	if excess <= 0 {
		return records
	}
	for i := 1; i < len(deleted); i++ {
		for j := i; j > 0; j-- {
			if !annotationRecordTime(records[deleted[j]]).Before(annotationRecordTime(records[deleted[j-1]])) {
				break
			}
			deleted[j], deleted[j-1] = deleted[j-1], deleted[j]
		}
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

func markAbsentUIDs(records []failurepropagation.FailureRecord, live map[types.UID]struct{}) bool {
	now := metav1.Now()
	changed := false
	for i := range records {
		uid := records[i].Spec.NutanixMachineRef.UID
		if uid == "" || records[i].Status.MachineDeleted {
			continue
		}
		if _, ok := live[uid]; ok {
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

func recordsHaveUID(doc failurepropagation.FailureDocument, uid types.UID) bool {
	for i := range doc.Records {
		if doc.Records[i].Spec.NutanixMachineRef.UID == uid {
			return true
		}
	}
	return false
}

func recordsHaveName(doc failurepropagation.FailureDocument, name string) bool {
	for i := range doc.Records {
		if doc.Records[i].Spec.NutanixMachineRef.Name == name {
			return true
		}
	}
	return false
}

func sparseTombstone(nm *infrav1.NutanixMachine) bool {
	if nm == nil {
		return true
	}
	if nm.UID != "" {
		return false
	}
	if len(nm.Labels) > 0 || len(nm.Annotations) > 0 {
		return false
	}
	if nm.Status.FailureReason != nil && *nm.Status.FailureReason != "" {
		return false
	}
	if nm.Status.FailureMessage != nil && *nm.Status.FailureMessage != "" {
		return false
	}
	return true
}

func missingAPIError(err error) bool {
	return meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err)
}
