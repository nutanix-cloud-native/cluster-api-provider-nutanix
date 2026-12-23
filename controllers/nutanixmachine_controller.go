/*
Copyright 2022 Nutanix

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
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	multidomainModels "github.com/nutanix/ntnx-api-golang-clients/multidomain-go-client/v4/models/multidomain/v4/config"
	prismModels "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
	vmmconfig "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/vmm/v4/ahv/config"
	imageModels "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/vmm/v4/content"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	apitypes "k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/utils/ptr"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // suppress complaining on Deprecated package
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"         //nolint:staticcheck // suppress complaining on Deprecated package
	v1beta2conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions/v1beta2" //nolint:staticcheck // suppress complaining on Deprecated package
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"                   //nolint:staticcheck // suppress complaining on Deprecated package

	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	nctx "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/context"
	capxmetrics "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/metrics"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/services"
	"github.com/nutanix-cloud-native/prism-go-client/converged"
	v4Converged "github.com/nutanix-cloud-native/prism-go-client/converged/v4"
	prismclientv3 "github.com/nutanix-cloud-native/prism-go-client/v3"
)

const nutanixClusterGoneRequeueAfter = 1 * time.Minute

var (
	minMachineSystemDiskSize resource.Quantity
	minMachineDataDiskSize   resource.Quantity
	minMachineMemorySize     resource.Quantity
	minVCPUsPerSocket        = 1
	minVCPUSockets           = 1
)

const (
	vmCustomAttributePrefix4ProviderID = "providerid:"
)

// errVMCreationInProgress is a sentinel error signalling that the VM creation task has been
// submitted to Prism Central but has not yet reached a terminal state. It is not a failure:
// the reconcile should requeue and re-check on a later cycle rather than block the worker
// waiting for the task to complete. See createAndWaitForVM and the Reconcile create path.
var errVMCreationInProgress = errors.New("vm creation task still in progress")

// errVMCreationTaskNotFound means the stored create-task UUID is gone. The caller should
// drop the annotation and fall back to the idempotent getOrCreateVM path.
var errVMCreationTaskNotFound = errors.New("vm creation task not found")

// vmEntityRel is the Prism v4 Rel for an AHV VM on a create task's EntitiesAffected
// list. Real PC and ntnx-sim report "vmm:ahv:config:vm". "vmm:ahv:vm" is accepted
// as well because some Prism builds omit the config segment.
const (
	vmEntityRel      = "vmm:ahv:config:vm"
	vmEntityRelShort = "vmm:ahv:vm"
)

func isVMTaskEntityRel(rel string) bool {
	return rel == vmEntityRel || rel == vmEntityRelShort
}

// isVMCreationInProgress reports whether err is (or wraps) errVMCreationInProgress.
func isVMCreationInProgress(err error) bool {
	return errors.Is(err, errVMCreationInProgress)
}

// isVMCreationTaskNotFound reports whether err is (or wraps) errVMCreationTaskNotFound.
func isVMCreationTaskNotFound(err error) bool {
	return errors.Is(err, errVMCreationTaskNotFound)
}

func setVMCreationTaskID(machine *infrav1.NutanixMachine, taskUUID string) {
	if machine.Annotations == nil {
		machine.Annotations = map[string]string{}
	}
	machine.Annotations[VMCreationTaskIDAnnotation] = taskUUID
}

func clearVMCreationTaskID(machine *infrav1.NutanixMachine) {
	if machine.Annotations == nil {
		return
	}
	delete(machine.Annotations, VMCreationTaskIDAnnotation)
}

func setVMDeletionTaskID(machine *infrav1.NutanixMachine, taskUUID string) {
	if machine.Annotations == nil {
		machine.Annotations = map[string]string{}
	}
	machine.Annotations[VMDeletionTaskIDAnnotation] = taskUUID
}

func clearVMDeletionTaskID(machine *infrav1.NutanixMachine) {
	if machine.Annotations == nil {
		return
	}
	delete(machine.Annotations, VMDeletionTaskIDAnnotation)
}

func init() {
	minMachineSystemDiskSize = resource.MustParse("20Gi")
	minMachineDataDiskSize = resource.MustParse("1Gi")
	minMachineMemorySize = resource.MustParse("2Gi")
}

// NutanixMachineReconciler reconciles a NutanixMachine object
type NutanixMachineReconciler struct {
	client.Client
	// APIReader reads directly from the API server (bypassing the cache). Metro VM placement uses it
	// to enumerate sibling NutanixMachines so concurrent reconciles all observe the same set and
	// compute the same balanced placement, instead of racing on a stale informer cache.
	APIReader         client.Reader
	SecretInformer    coreinformers.SecretInformer
	ConfigMapInformer coreinformers.ConfigMapInformer
	Scheme            *runtime.Scheme
	controllerConfig  *ControllerConfig
	// metroPlacementLocks serializes metro placement per namespace/cluster/metro inside this process.
	// The critical section is the uncached sibling list, the least-count simulation, and the native
	// placement label patch. It is not held across Prism calls. Replicas do not share the lock.
	metroPlacementLocks sync.Map // map[string]*sync.Mutex
}

func NewNutanixMachineReconciler(client client.Client, secretInformer coreinformers.SecretInformer, configMapInformer coreinformers.ConfigMapInformer, scheme *runtime.Scheme, copts ...ControllerConfigOpts) (*NutanixMachineReconciler, error) {
	controllerConf := &ControllerConfig{}
	for _, opt := range copts {
		if err := opt(controllerConf); err != nil {
			return nil, err
		}
	}

	return &NutanixMachineReconciler{
		Client:            client,
		SecretInformer:    secretInformer,
		ConfigMapInformer: configMapInformer,
		Scheme:            scheme,
		controllerConfig:  controllerConf,
	}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *NutanixMachineReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	copts := controller.Options{
		MaxConcurrentReconciles: r.controllerConfig.MaxConcurrentReconciles,
		RateLimiter:             r.controllerConfig.RateLimiter,
		SkipNameValidation:      ptr.To(r.controllerConfig.SkipNameValidation),
	}

	clusterToObjectFunc, err := capiutil.ClusterToTypedObjectsMapper(r.Client, &infrav1.NutanixMachineList{}, mgr.GetScheme())
	if err != nil {
		return fmt.Errorf("failed to create mapper for Cluster to NutanixMachine: %s", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("nutanixmachine-controller").
		For(&infrav1.NutanixMachine{}).
		// Watch the CAPI resource that owns this infrastructure resource.
		Watches(
			&capiv1beta2.Machine{},
			handler.EnqueueRequestsFromMapFunc(
				capiutil.MachineToInfrastructureMapFunc(
					infrav1.GroupVersion.WithKind("NutanixMachine"),
				),
			),
		).
		Watches(
			&infrav1.NutanixCluster{},
			handler.EnqueueRequestsFromMapFunc(
				r.mapNutanixClusterToNutanixMachines(),
			),
		).
		Watches(
			&capiv1beta2.Cluster{},
			handler.EnqueueRequestsFromMapFunc(clusterToObjectFunc),
			builder.WithPredicates(predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(r.Scheme, ctrl.LoggerFrom(ctx))),
		).
		WithOptions(copts).
		Complete(r)
}

func (r *NutanixMachineReconciler) mapNutanixClusterToNutanixMachines() handler.MapFunc {
	return func(ctx context.Context, o client.Object) []ctrl.Request {
		log := ctrl.LoggerFrom(ctx)
		nutanixCluster, ok := o.(*infrav1.NutanixCluster)
		if !ok {
			log.Error(fmt.Errorf("expected a NutanixCluster object in mapNutanixClusterToNutanixMachines but was %T", o), "unexpected type")
			return nil
		}

		cluster, err := capiutil.GetOwnerCluster(ctx, r.Client, nutanixCluster.ObjectMeta)
		if apierrors.IsNotFound(err) || cluster == nil {
			log.V(1).Info(fmt.Sprintf("CAPI cluster for NutanixCluster %s not found", nutanixCluster.Name))
			return nil
		}
		if err != nil {
			log.Error(err, "error occurred finding CAPI cluster for NutanixCluster")
			return nil
		}
		searchLabels := map[string]string{capiv1beta2.ClusterNameLabel: cluster.Name}
		machineList := &capiv1beta2.MachineList{}
		if err := r.List(ctx, machineList, client.InNamespace(cluster.Namespace), client.MatchingLabels(searchLabels)); err != nil {
			log.V(1).Error(err, "failed to list machines for cluster")
			return nil
		}
		requests := make([]ctrl.Request, 0)
		for _, m := range machineList.Items {
			if m.Spec.InfrastructureRef.Name == "" || m.Spec.InfrastructureRef.Kind != "NutanixMachine" {
				continue
			}

			name := client.ObjectKey{Namespace: m.Namespace, Name: m.Spec.InfrastructureRef.Name}
			requests = append(requests, ctrl.Request{NamespacedName: name})
		}

		return requests
	}
}

//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;update;delete
//+kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;update;delete
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines;machines/status,verbs=get;list;watch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixmachines,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixmachines/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixmachines/finalizers,verbs=update
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixclusters,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=kubeadmconfigs,verbs=get;list;watch;update;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the NutanixMachine object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.8.3/pkg/reconcile
func (r *NutanixMachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, reterr error) {
	log := log.FromContext(ctx)
	log.Info("Reconciling the NutanixMachine.")

	// Get the NutanixMachine resource for this request.
	ntxMachine := &infrav1.NutanixMachine{}
	err := r.Get(ctx, req.NamespacedName, ntxMachine)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("NutanixMachine not found. Ignoring since object must be deleted.")
			return reconcile.Result{}, nil
		}

		// Error reading the object - requeue the request.
		log.Error(err, "Failed to fetch the NutanixMachine object")
		return reconcile.Result{}, err
	}

	// Fetch the CAPI Machine.
	machine, err := capiutil.GetOwnerMachine(ctx, r.Client, ntxMachine.ObjectMeta)
	if err != nil {
		log.Error(err, "Failed to fetch the owner CAPI Machine object")
		return reconcile.Result{}, err
	}
	if machine == nil {
		log.Info("Waiting for capi Machine Controller to set OwnerRef on NutanixMachine")
		return reconcile.Result{}, nil
	}
	log.Info(fmt.Sprintf("Fetched the owner Machine: %s", machine.Name))

	// Fetch the CAPI Cluster.
	cluster, err := capiutil.GetClusterFromMetadata(ctx, r.Client, machine.ObjectMeta)
	if err != nil {
		log.Error(err, "Machine is missing cluster label or cluster does not exist")
		return reconcile.Result{}, nil
	}
	if annotations.IsPaused(cluster, machine) {
		log.V(1).Info("linked to a cluster that is paused")
		return reconcile.Result{}, nil
	}

	// Fetch the NutanixCluster
	ntxCluster := &infrav1.NutanixCluster{}
	nclKey := client.ObjectKey{
		Namespace: cluster.Namespace,
		Name:      cluster.Spec.InfrastructureRef.Name,
	}
	machineDeleting := !ntxMachine.DeletionTimestamp.IsZero()
	err = r.Get(ctx, nclKey, ntxCluster)
	if err != nil {
		if !apierrors.IsNotFound(err) || !machineDeleting {
			log.Error(err, "Waiting for NutanixCluster")
			return reconcile.Result{}, nil
		}
		log.Info("NutanixCluster not found while NutanixMachine is deleting")
		ntxCluster = nil
		err = nil
	}

	// Initialize the patch helper.
	patchHelper, err := v1beta1patch.NewHelper(ntxMachine, r.Client)
	if err != nil {
		log.Error(err, "failed to configure the patch helper")
		return ctrl.Result{Requeue: true}, nil
	}

	log.Info(fmt.Sprintf("Reconciling NutanixMachine %s in namespace %s", ntxMachine.Name, ntxMachine.Namespace))

	var v3Client *prismclientv3.Client
	var convergedClient *v4Converged.Client
	if ntxCluster != nil {
		// Create a Nutanix client for the NutanixCluster.
		v3Client, err = getPrismCentralClientForCluster(ctx, ntxCluster, r.SecretInformer, r.ConfigMapInformer)
		if err != nil {
			log.Error(err, "error occurred while fetching prism central client")
			capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixMachine, capxmetrics.OpPCClientInit, err, false)
			return reconcile.Result{}, err
		}

		convergedClient, err = getPrismCentralConvergedV4ClientForCluster(ctx, ntxCluster, r.SecretInformer, r.ConfigMapInformer)
		if err != nil {
			log.Error(err, "error occurred while fetching prism central converged client")
			capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixMachine, capxmetrics.OpPCClientInit, err, false)
			return reconcile.Result{}, err
		}
	}

	rctx := &nctx.MachineContext{
		Context:         ctx,
		Cluster:         cluster,
		Machine:         machine,
		NutanixCluster:  ntxCluster,
		NutanixMachine:  ntxMachine,
		NutanixClient:   v3Client,
		ConvergedClient: convergedClient,
		Datastore:       map[string]*string{},
	}

	defer func() {
		if err == nil {
			// Always attempt to Patch the NutanixMachine object and its status after each reconciliation.
			// Once the last finalizer is removed the object can be gone before the patch lands.
			if patchErr := patchHelper.Patch(ctx, ntxMachine); patchErr != nil {
				objectGone := machineDeleting && len(ntxMachine.Finalizers) == 0 &&
					kerrors.FilterOut(errors.Cause(patchErr), apierrors.IsNotFound) == nil
				if !objectGone {
					log.Error(patchErr, "failed to patch NutanixMachine")
					reterr = kerrors.NewAggregate([]error{reterr, patchErr})
				}
			} else {
				// Terminal metrics follow the persisted FailureReason, not the in-memory decision.
				commitPendingInfraFailure(rctx)
			}
			log.V(1).Info(fmt.Sprintf("Patched NutanixMachine. Spec: %+v. Status: %+v.",
				ntxMachine.Spec, ntxMachine.Status))
		} else {
			log.Error(err, "not patching NutanixMachine since error occurred")
		}
	}()

	// Handle deleted machines
	if machineDeleting {
		return r.reconcileDelete(rctx)
	}

	// Handle non-deleted machines
	return r.reconcileNormal(rctx)
}

func (r *NutanixMachineReconciler) reconcileDelete(rctx *nctx.MachineContext) (reconcile.Result, error) {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	vmName := rctx.Machine.Name
	log.Info(fmt.Sprintf("Handling deletion of VM: %s", vmName))
	v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, capiv1beta1.DeletingReason, capiv1beta1.ConditionSeverityInfo, "")
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:   string(infrav1.VMProvisionedCondition),
		Status: metav1.ConditionFalse,
		Reason: capiv1beta1.DeletingReason,
	})

	// Project resolution/validation is intentionally skipped during delete.
	// We already have the VM UUID, so we delete that specific VM regardless of
	// project membership. Resolving the project here would only add failure
	// modes (e.g. project lookup errors) that can block deletion indefinitely.
	vmUUID, err := GetVMUUID(rctx.Machine, rctx.NutanixMachine)
	if err != nil {
		errorMsg := fmt.Errorf("failed to get VM UUID during delete: %w", err)
		log.Error(errorMsg, "failed to delete VM")
		return reconcile.Result{}, errorMsg
	}

	// Without the NutanixCluster there are no Prism credentials, so a recorded VM cannot be
	// deleted. Dropping the finalizer in that case would leak the VM, so keep it and surface
	// the problem for an operator.
	if rctx.NutanixCluster == nil {
		if vmUUID == "" {
			log.Info(fmt.Sprintf("NutanixCluster is gone and no VM was recorded for %s; removing finalizers", vmName))
			ctrlutil.RemoveFinalizer(rctx.NutanixMachine, infrav1.NutanixMachineFinalizer)
			ctrlutil.RemoveFinalizer(rctx.NutanixMachine, infrav1.DeprecatedNutanixMachineFinalizer)
			return reconcile.Result{}, nil
		}
		errorMsg := fmt.Sprintf("cannot delete VM %s with UUID %s: NutanixCluster no longer exists, so Prism Central credentials are unavailable", vmName, vmUUID)
		log.Info(errorMsg)
		v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.DeletionFailed, capiv1beta1.ConditionSeverityError, "%s", errorMsg)
		v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
			Type:    string(infrav1.VMProvisionedCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.DeletionFailed,
			Message: errorMsg,
		})
		return reconcile.Result{RequeueAfter: nutanixClusterGoneRequeueAfter}, nil
	}

	return r.continueVMDeletion(rctx, vmUUID, true)
}

// continueVMDeletion polls a recorded delete task before looking the VM up.
// allowSubmit is false after this reconcile has already called DeleteAsync, so a
// task that finishes immediately is followed by one more lookup (to drop
// finalizers when the VM is gone) without submitting a second delete in a loop.
func (r *NutanixMachineReconciler) continueVMDeletion(rctx *nctx.MachineContext, vmUUID string, allowSubmit bool) (reconcile.Result, error) {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	convergedClient := rctx.ConvergedClient
	vmName := rctx.Machine.Name

	justCompletedDeletion := false
	if taskID := rctx.NutanixMachine.Annotations[VMDeletionTaskIDAnnotation]; taskID != "" {
		result, fallThrough, completed, pollErr := r.pollPendingVMDeletion(rctx, taskID)
		justCompletedDeletion = completed
		if !fallThrough {
			return result, pollErr
		}
	}

	// Check if VMUUID is absent
	if vmUUID == "" {
		log.Info(fmt.Sprintf("VM UUID was not found in spec for VM %s. Skipping delete", vmName))
		log.Info(fmt.Sprintf("Removing finalizers for VM %s during delete reconciliation", vmName))
		ctrlutil.RemoveFinalizer(rctx.NutanixMachine, infrav1.NutanixMachineFinalizer)
		ctrlutil.RemoveFinalizer(rctx.NutanixMachine, infrav1.DeprecatedNutanixMachineFinalizer)
		return reconcile.Result{}, nil
	}

	vm, waitForRecovered, err := r.vmToDelete(rctx, vmUUID, vmName)
	if err != nil {
		errorMsg := fmt.Errorf("error finding VM %s with UUID %s: %w", vmName, vmUUID, err)
		log.Error(errorMsg, "error finding VM")
		v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.DeletionFailed, capiv1beta1.ConditionSeverityWarning, "%s", errorMsg.Error())
		v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
			Type:    string(infrav1.VMProvisionedCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.DeletionFailed,
			Message: errorMsg.Error(),
		})
		noteInfraAttempt(rctx, capxmetrics.OpVMDelete, errorMsg, false)
		return reconcile.Result{}, errorMsg
	}
	if waitForRecovered {
		log.Info(fmt.Sprintf("recorded VM %s with UUID %s is decoupled; waiting for a recovered non-decoupled VM", vmName, vmUUID))
		return reconcile.Result{RequeueAfter: 5 * time.Second}, nil
	}

	if vm == nil {
		log.Info(fmt.Sprintf("no live VM remains for %s (recorded UUID %s); removing finalizers", vmName, vmUUID))
		if capxmetrics.ShouldRecordAlreadyAbsent(allowSubmit, justCompletedDeletion) {
			capxmetrics.Default().RecordIdempotent(capxmetrics.ResourceNutanixMachine, capxmetrics.OpVMDelete, capxmetrics.ReasonAlreadyAbsent)
		}
		ctrlutil.RemoveFinalizer(rctx.NutanixMachine, infrav1.NutanixMachineFinalizer)
		ctrlutil.RemoveFinalizer(rctx.NutanixMachine, infrav1.DeprecatedNutanixMachineFinalizer)
		return reconcile.Result{}, nil
	}

	if vm.Name == nil {
		return reconcile.Result{}, fmt.Errorf("found VM with UUID %s but name was empty", ptr.Deref(vm.ExtId, vmUUID))
	}
	targetUUID := ptr.Deref(vm.ExtId, vmUUID)
	if targetUUID == "" {
		return reconcile.Result{}, fmt.Errorf("found VM %s but UUID was empty", *vm.Name)
	}

	// Check if the VM name matches the Machine name or the NutanixMachine name.
	// Earlier, we were creating VMs with the same name as the NutanixMachine name.
	// Now, we create VMs with the same name as the Machine name in line with other CAPI providers.
	// This check is to ensure that we are deleting the correct VM for both cases as older CAPX VMs
	// will have the NutanixMachine name as the VM name.
	if *vm.Name != vmName && *vm.Name != rctx.NutanixMachine.Name {
		return reconcile.Result{}, fmt.Errorf("found VM with UUID %s but name %s did not match Machine name %s or NutanixMachineName %s", targetUUID, *vm.Name, vmName, rctx.NutanixMachine.Name)
	}

	log.V(1).Info(fmt.Sprintf("Found VM %s with UUID %s.", *vm.Name, targetUUID))

	taskInProgress, err := VmHasTaskInProgress(ctx, convergedClient, targetUUID, nil, rctx.PCVersion)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while fetching running task from VM: %w", err)
		log.Error(errorMsg, "error fetching running task from VM")
		v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.DeletionFailed, capiv1beta1.ConditionSeverityWarning, "%s", errorMsg.Error())
		v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
			Type:    string(infrav1.VMProvisionedCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.DeletionFailed,
			Message: errorMsg.Error(),
		})
		noteInfraAttempt(rctx, capxmetrics.OpVMDelete, errorMsg, false)
		return reconcile.Result{}, errorMsg
	}
	if taskInProgress {
		log.Info(fmt.Sprintf("VM %s has tasks in progress. Requeuing", vmName))
		return reconcile.Result{RequeueAfter: 5 * time.Second}, nil
	} else {
		log.V(1).Info(fmt.Sprintf("no running tasks anymore... Initiating delete for VM %s with UUID %s", vmName, targetUUID))
	}

	var vgDetachNeeded bool
	for _, disk := range vm.Disks {
		if isBackedByVolumeGroupReference(&disk) {
			vgDetachNeeded = true
			break
		}
	}
	if vgDetachNeeded {
		if err := r.detachVolumeGroups(rctx, vmName, targetUUID, vm.Disks); err != nil {
			err := fmt.Errorf("failed to detach volume groups from VM %s with UUID %s: %w", vmName, targetUUID, err)
			log.Error(err, "failed to detach volume groups from VM")
			v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.VolumeGroupDetachFailed, capiv1beta1.ConditionSeverityWarning, "%s", err.Error())
			v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
				Type:    string(infrav1.VMProvisionedCondition),
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.VolumeGroupDetachFailed,
				Message: err.Error(),
			})
			noteInfraAttempt(rctx, capxmetrics.OpVMDelete, err, false)

			return reconcile.Result{}, err
		}

		// Requeue to wait for volume group detach tasks to complete. This is done instead of blocking on task
		// completion to avoid long-running reconcile loops.
		log.Info(fmt.Sprintf("detaching volume groups from VM %s with UUID %s; requeueing again after %s", vmName, targetUUID, detachVGRequeueAfter))
		return reconcile.Result{RequeueAfter: detachVGRequeueAfter}, nil
	}

	if !allowSubmit {
		log.Info(fmt.Sprintf("VM delete task for %s completed but VM %s with UUID %s is still present; requeueing", vmName, *vm.Name, targetUUID))
		return reconcile.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Delete the VM since the VM was found (err was nil)
	deleteTaskUUID, err := DeleteVM(ctx, convergedClient, vmName, targetUUID)
	if err != nil {
		err := fmt.Errorf("failed to delete VM %s with UUID %s: %w", vmName, targetUUID, err)
		log.Error(err, "failed to delete VM")
		noteInfraAttempt(rctx, capxmetrics.OpVMDelete, err, false)
		v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.DeletionFailed, capiv1beta1.ConditionSeverityWarning, "%s", err.Error())
		v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
			Type:    string(infrav1.VMProvisionedCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.DeletionFailed,
			Message: err.Error(),
		})

		return reconcile.Result{}, err
	}
	// Record the task before the status check so a still-running delete is polled
	// on the next reconcile instead of calling DeleteAsync again.
	setVMDeletionTaskID(rctx.NutanixMachine, deleteTaskUUID)
	log.Info(fmt.Sprintf("Deletion task with UUID %s received for vm %s with UUID %s", deleteTaskUUID, vmName, targetUUID))
	return r.continueVMDeletion(rctx, vmUUID, false)
}

// pollPendingVMDeletion checks a previously submitted VM delete task once.
//
// fallThrough is true when the annotation was cleared and the caller should
// continue with the normal VM lookup (task succeeded, or the task is gone).
// Otherwise result and err are the reconcile outcome and the caller must return them.
//
//   - QUEUED/RUNNING/CANCELING, empty status, or a transient Tasks.Get error: requeue and keep the annotation.
//   - SUCCEEDED or task not found: clear the annotation and fall through.
//   - FAILED/CANCELED: clear the annotation, mark DeletionFailed, and return the error.
func (r *NutanixMachineReconciler) pollPendingVMDeletion(rctx *nctx.MachineContext, taskUUID string) (reconcile.Result, bool, bool, error) {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	vmName := ""
	if rctx.Machine != nil {
		vmName = rctx.Machine.Name
	}

	task, err := rctx.ConvergedClient.Tasks.Get(ctx, taskUUID)
	if err != nil {
		if converged.IsNotFound(err) {
			// Prism dropped the task. Lookup is the recovery, not a failed delete.
			// Recording not_found here shares one series across machines and trips
			// CAPXInfraOperationRetrying on a normal fallback.
			log.Info(fmt.Sprintf("VM deletion task %s for VM %s was not found; falling back to VM lookup", taskUUID, vmName))
			clearVMDeletionTaskID(rctx.NutanixMachine)
			return reconcile.Result{}, true, false, nil
		}
		log.Info(fmt.Sprintf("failed to get VM deletion task %s for VM %s; will requeue: %v", taskUUID, vmName, err))
		noteInfraAttempt(rctx, capxmetrics.OpVMDelete, err, false)
		return reconcile.Result{RequeueAfter: 5 * time.Second}, false, false, nil
	}
	if task == nil || task.Status == nil {
		log.Info(fmt.Sprintf("VM deletion task %s for VM %s has no status yet; will requeue", taskUUID, vmName))
		return reconcile.Result{RequeueAfter: 5 * time.Second}, false, false, nil
	}

	switch *task.Status {
	case prismModels.TASKSTATUS_SUCCEEDED:
		log.Info(fmt.Sprintf("VM deletion task %s for VM %s succeeded", taskUUID, vmName))
		if observeTerminalPrismTask(capxmetrics.OpVMDelete, task, capxmetrics.ResultSuccess) {
			recordInfraSuccess(capxmetrics.OpVMDelete)
		}
		clearVMDeletionTaskID(rctx.NutanixMachine)
		return reconcile.Result{}, true, true, nil
	case prismModels.TASKSTATUS_CANCELING:
		log.Info(fmt.Sprintf("VM deletion task %s for VM %s is CANCELING; requeueing", taskUUID, vmName))
		return reconcile.Result{RequeueAfter: 5 * time.Second}, false, false, nil
	case prismModels.TASKSTATUS_FAILED, prismModels.TASKSTATUS_CANCELED:
		firstTaskSample := observeTerminalPrismTask(capxmetrics.OpVMDelete, task, capxmetrics.ResultError)
		clearVMDeletionTaskID(rctx.NutanixMachine)
		var taskErr error
		if *task.Status == prismModels.TASKSTATUS_CANCELED {
			taskErr = fmt.Errorf("task %s was canceled: %w", taskUUID, converged.ErrTaskFailed)
		} else {
			taskErr = taskFailedErrorFromPrismTask(taskUUID, task)
		}
		taskErr = enrichTaskErrorWithFailedSubtasks(ctx, rctx.ConvergedClient, taskUUID, taskErr)
		errorMsg := fmt.Errorf("failed to delete VM %s: %w", vmName, taskErr)
		log.Error(errorMsg, "failed to delete VM")
		v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.DeletionFailed, capiv1beta1.ConditionSeverityWarning, "%s", errorMsg.Error())
		v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
			Type:    string(infrav1.VMProvisionedCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.DeletionFailed,
			Message: errorMsg.Error(),
		})
		// Delete keeps retrying, so this is not terminal even though the task itself failed.
		// A stale-cache reconcile, or one whose annotation-clearing patch failed, re-polls
		// the same failed task: count that Prism failure once.
		if firstTaskSample {
			noteInfraAttempt(rctx, capxmetrics.OpVMDelete, errorMsg, false)
		}
		return reconcile.Result{}, false, false, errorMsg
	default:
		log.Info(fmt.Sprintf("VM deletion task %s for VM %s is %s; requeueing to re-check on a later reconcile", taskUUID, vmName, task.Status.GetName()))
		return reconcile.Result{RequeueAfter: 5 * time.Second}, false, false, nil
	}
}

// vmToDelete returns the AHV VM CAPX should delete for this Machine.
//
// A DR-decoupled VM (original UUID after Metro UPFO) is never deleted; DR owns it.
// After the failed site returns, DR typically deletes that decoupled leftover. The
// migrated VM keeps the Machine name but a new UUID. If we only look at the recorded
// UUID we would drop the finalizer and leave that migrated VM orphaned — so we always
// look up a non-decoupled VM by name before giving up.
//
// The v3 Groups lookup is Metro-only. Non-metro (and project-scope / least-privilege)
// delete stays UUID-only so a Groups deny or timeout cannot block a normal Machine.
//
// wait is true when the recorded UUID is still decoupled and no recovered VM exists yet.
func (r *NutanixMachineReconciler) vmToDelete(rctx *nctx.MachineContext, recordedUUID, vmName string) (*vmmconfig.Vm, bool, error) {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	var v3Client prismclientv3.Service
	if rctx.NutanixClient != nil {
		v3Client = rctx.NutanixClient.V3
	}
	if v3Client == nil || !useMetroDRDeletePath(rctx) {
		vm, err := FindVMByUUID(ctx, rctx.ConvergedClient, recordedUUID, nil, rctx.PCVersion)
		return vm, false, err
	}

	decoupled, err := isVMDecoupled(ctx, v3Client, recordedUUID)
	if err != nil {
		return nil, false, err
	}
	if decoupled {
		log.Info(fmt.Sprintf("VM %s with UUID %s is decoupled; leaving it for DR", vmName, recordedUUID))
		setNutanixMachineAnnotation(rctx.NutanixMachine, skippedDecoupledVMUUIDAnnotation, recordedUUID)
		return r.resolveRecoveredVMForDelete(rctx, v3Client, vmName, true)
	}

	vm, err := FindVMByUUID(ctx, rctx.ConvergedClient, recordedUUID, nil, rctx.PCVersion)
	if err != nil {
		live, _, lookupErr := r.resolveRecoveredVMForDelete(rctx, v3Client, vmName, false)
		if lookupErr != nil {
			return nil, false, lookupErr
		}
		if live != nil {
			log.Info(fmt.Sprintf("recorded VM UUID %s lookup failed; deleting migrated VM %s with UUID %s by name", recordedUUID, vmName, ptr.Deref(live.ExtId, "")))
			return live, false, nil
		}
		return nil, false, err
	}
	if vm != nil {
		return vm, false, nil
	}

	// Recorded UUID is gone — DR likely deleted the decoupled leftover after the
	// site came back. Delete the migrated VM by name so it is not left orphaned.
	log.Info(fmt.Sprintf("recorded VM UUID %s is gone; looking for a migrated VM named %s", recordedUUID, vmName))
	return r.resolveRecoveredVMForDelete(rctx, v3Client, vmName, false)
}

// resolveRecoveredVMForDelete finds the non-decoupled VM to delete after skipping
// a decoupled original. If waitIfMissing is true and none exists yet, wait is true.
func (r *NutanixMachineReconciler) resolveRecoveredVMForDelete(rctx *nctx.MachineContext, v3Client prismclientv3.Service, vmName string, waitIfMissing bool) (*vmmconfig.Vm, bool, error) {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)

	if recoveredUUID := nutanixMachineAnnotation(rctx.NutanixMachine, recoveredVMUUIDAnnotation); recoveredUUID != "" {
		recoveredDecoupled, err := isVMDecoupled(ctx, v3Client, recoveredUUID)
		if err != nil {
			return nil, false, err
		}
		if recoveredDecoupled {
			log.Info(fmt.Sprintf("previously recovered VM %s is now decoupled; waiting for the next recovered generation", recoveredUUID))
			deleteNutanixMachineAnnotation(rctx.NutanixMachine, recoveredVMUUIDAnnotation)
		} else {
			vm, err := FindVMByUUID(ctx, rctx.ConvergedClient, recoveredUUID, nil, rctx.PCVersion)
			if err != nil {
				return nil, false, err
			}
			if vm == nil {
				log.Info(fmt.Sprintf("recovered VM %s has been deleted", recoveredUUID))
				return nil, false, nil
			}
			return vm, false, nil
		}
	}

	live, err := findNonDecoupledVMByName(ctx, rctx.ConvergedClient, v3Client, vmNamesForDelete(vmName, rctx.NutanixMachine.Name), nil, rctx.PCVersion)
	if err != nil {
		return nil, false, err
	}
	if live == nil || live.ExtId == nil || *live.ExtId == "" {
		return nil, waitIfMissing, nil
	}

	setNutanixMachineAnnotation(rctx.NutanixMachine, recoveredVMUUIDAnnotation, *live.ExtId)
	log.Info(fmt.Sprintf("found migrated VM %s with UUID %s to delete", vmName, *live.ExtId))
	return live, false, nil
}

func (r *NutanixMachineReconciler) detachVolumeGroups(rctx *nctx.MachineContext, vmName string, vmUUID string, vmDiskList []vmmconfig.Disk) error {
	if err := detachVolumeGroupsFromVM(rctx.Context, rctx.ConvergedClient, vmName, vmUUID, vmDiskList); err != nil {
		return fmt.Errorf("failed to detach volume groups from VM %s with UUID %s: %w", vmName, vmUUID, err)
	}
	return nil
}

//nolint:gocognit // reconcileNormal orchestrates the full VM provisioning flow; splitting it would reduce readability
func (r *NutanixMachineReconciler) reconcileNormal(rctx *nctx.MachineContext) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(rctx.Context)
	if rctx.NutanixMachine.Status.FailureReason != nil || rctx.NutanixMachine.Status.FailureMessage != nil {
		log.Error(fmt.Errorf("nutanix machine has failed. Will not reconcile"), "nutanix machine failed")
		return reconcile.Result{}, nil
	}
	log.Info("Handling NutanixMachine reconciling")
	var err error

	// Add finalizer first if not exist to avoid the race condition between init and delete
	if !ctrlutil.ContainsFinalizer(rctx.NutanixMachine, infrav1.NutanixMachineFinalizer) {
		ctrlutil.AddFinalizer(rctx.NutanixMachine, infrav1.NutanixMachineFinalizer)
	}
	ctrlutil.RemoveFinalizer(rctx.NutanixMachine, infrav1.DeprecatedNutanixMachineFinalizer)

	log.V(1).Info(fmt.Sprintf("Checking current machine status for machine %s: Status %+v Spec %+v", rctx.NutanixMachine.Name, rctx.NutanixMachine.Status, rctx.NutanixMachine.Spec))
	if rctx.NutanixMachine.Status.Ready {
		infraReady := rctx.Cluster.Status.Initialization.InfrastructureProvisioned != nil && *rctx.Cluster.Status.Initialization.InfrastructureProvisioned
		if !infraReady || rctx.Machine.Spec.ProviderID == "" {
			log.Info("The NutanixMachine is ready, wait for the owner Machine's update.")
			return reconcile.Result{RequeueAfter: 5 * time.Second}, nil
		}
		log.Info(fmt.Sprintf("The NutanixMachine is ready, providerID: %s", rctx.NutanixMachine.Spec.ProviderID))

		// Sync VmUUID with SystemUUID if they differ
		if err := r.syncVmUUID(rctx, rctx.NutanixMachine.Status.VmUUID); err != nil {
			log.Error(err, "Failed to sync VmUUID with SystemUUID")
			return reconcile.Result{}, err
		}

		return reconcile.Result{}, nil
	}

	// Make sure Cluster.Status.InfrastructureReady is true
	log.Info("Checking if cluster infrastructure is ready")
	infraReady := rctx.Cluster.Status.Initialization.InfrastructureProvisioned != nil && *rctx.Cluster.Status.Initialization.InfrastructureProvisioned
	if !infraReady {
		log.Info("The cluster infrastructure is not ready yet")
		v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.ClusterInfrastructureNotReady, capiv1beta1.ConditionSeverityInfo, "")
		v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
			Type:   string(infrav1.VMProvisionedCondition),
			Status: metav1.ConditionFalse,
			Reason: infrav1.ClusterInfrastructureNotReady,
		})
		return reconcile.Result{}, nil
	}

	// Make sure bootstrap data is available and populated.
	if ready := r.ensureBootstrapRef(rctx); !ready {
		return reconcile.Result{}, nil
	}
	// The stuck clock starts here, after bootstrap data exists, not at object creation.
	capxmetrics.StampVMCreateStartedAt(rctx.NutanixMachine, nowFunc())

	// A create task already submitted to Prism is polled by UUID. That is one Tasks.Get,
	// and it skips PC version, project, resource-group, and VM-spec lookups while the
	// task is still running. A missing task falls through to the full create path.
	// A failed task is classified once the project is resolved and never re-creates
	// in this reconcile.
	var vm *vmmconfig.Vm
	var failedCreateErr error
	if taskID := rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation]; taskID != "" && rctx.NutanixMachine.Status.VmUUID == "" {
		pollVM, pollErr := r.pollPendingVMCreation(rctx, taskID)
		switch {
		case pollErr == nil:
			vm = pollVM
		case isVMCreationInProgress(pollErr):
			log.Info(fmt.Sprintf("VM %s creation is still in progress; requeueing.", rctx.Machine.Name))
			return reconcile.Result{RequeueAfter: 5 * time.Second}, nil
		case isPrismTaskFailed(pollErr):
			failedCreateErr = pollErr
		case isVMCreationTaskNotFound(pollErr):
		default:
			log.Error(pollErr, fmt.Sprintf("Failed to create VM %s.", rctx.Machine.Name))
			return reconcile.Result{}, pollErr
		}
	}

	// Get the PC version
	pcVersion, err := rctx.ConvergedClient.DomainManager.GetPrismCentralVersion(rctx.Context)
	if err != nil {
		log.Error(err, fmt.Sprintf("failed to get the PC version for cluster %s", rctx.NutanixCluster.Name))
		versionErr := fmt.Errorf("failed to get the PC version for cluster %s: %w", rctx.NutanixCluster.Name, err)
		// PC version lookup does not set FailureReason. Each reconcile is a new attempt.
		noteInfraAttempt(rctx, capxmetrics.OpPCVersion, versionErr, false)
		return reconcile.Result{}, versionErr
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpPCVersion)

	rctx.PCVersion = pcVersion
	log.V(1).Info(fmt.Sprintf("PC version %s", pcVersion))

	// Get project policy annotation and set it on the NutanixMachine object
	projectPolicy, ok := rctx.Cluster.Annotations[CAPXProjectPolicyAnnotation]
	if !ok {
		projectPolicy = CAPXProjectPolicyUnrestricted
	}

	rctx.ProjectPolicy = projectPolicy
	log.V(1).Info(fmt.Sprintf("Project policy %s on the NutanixMachine object: %s", projectPolicy, rctx.NutanixMachine.Name))

	// Resolve effective project early for project-scoped lookups
	effectiveProject, err := r.resolveEffectiveProject(rctx)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while resolving project for VM %s: %w", rctx.Machine.Name, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpProject, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpProject, errorMsg, false)
		}
		return reconcile.Result{}, errorMsg
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpProject)
	if err := r.validateProjectPolicy(rctx, effectiveProject); err != nil {
		errorMsg := fmt.Errorf("project policy validation failed for VM %s: %w", rctx.Machine.Name, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpProjectPolicy, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpProjectPolicy, errorMsg, false)
		}
		return reconcile.Result{}, errorMsg
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpProjectPolicy)
	if effectiveProject != nil {
		log.V(1).Info(fmt.Sprintf("Effective project ExtID for VM %s: %s", rctx.Machine.Name, *effectiveProject.ExtID))
	} else {
		log.V(1).Info(fmt.Sprintf("No project validation for VM %s (PC < 7.6)", rctx.Machine.Name))
	}

	// Resolve the project-scoped resource group (PC 7.6+ only) when a VM spec still has to
	// be built. A VM already adopted from a succeeded create task skips this lookup.
	// Resource groups are a PC 7.6+ concept, so skip resolution entirely on older PC
	// versions even when an explicit (v3-resolved) project is present.
	var resourceGroup *multidomainModels.ResourceGroup
	if vm == nil && failedCreateErr == nil && services.IsPCVersionHigherThan75(rctx.PCVersion) && effectiveProject != nil && effectiveProject.ExtID != nil {
		resourceGroup, err = resolveResourceGroup(rctx, effectiveProject)
		if err != nil {
			errorMsg := fmt.Errorf("failed to resolve resource group for VM %s: %w", rctx.Machine.Name, err)
			if !isRetryableAPIError(err) {
				setInfraFailure(rctx, capxmetrics.OpResourceGroup, createErrorFailureReason, errorMsg)
			} else {
				noteInfraAttempt(rctx, capxmetrics.OpResourceGroup, errorMsg, false)
			}
			return reconcile.Result{}, errorMsg
		}
		recordCreateStepSuccess(rctx, capxmetrics.OpResourceGroup)
		if resourceGroup != nil {
			log.V(1).Info(fmt.Sprintf("Resolved resource group %s for VM %s", *resourceGroup.ExtId, rctx.Machine.Name))
		}
	}

	// Create or get existing VM. Skipped when pollPendingVMCreation already adopted one.
	if vm == nil {
		if failedCreateErr != nil {
			var projectExtID *string
			if effectiveProject != nil {
				projectExtID = effectiveProject.ExtID
			}
			vm, err = r.handleFailedVMCreate(rctx, failedCreateErr, projectExtID)
		} else {
			vm, err = r.getOrCreateVM(rctx, effectiveProject, resourceGroup)
		}
		if err != nil {
			// The VM creation task has been submitted to Prism Central but has not yet completed.
			// This is not a failure: requeue and re-check the task on a later reconcile instead of
			// blocking the worker. The task UUID is stored on the machine, so the next reconcile
			// polls that task instead of rebuilding the spec. See createAndWaitForVM.
			if isVMCreationInProgress(err) {
				log.Info(fmt.Sprintf("VM %s creation is still in progress; requeueing.", rctx.Machine.Name))
				return reconcile.Result{RequeueAfter: 5 * time.Second}, nil
			}
			if requeueAfter, ok := requeueAfterFromError(err); ok {
				if services.IsNoAvailableGPUs(err) {
					log.Info(fmt.Sprintf("Waiting for a free GPU to create VM %s: %v", rctx.Machine.Name, err))
				} else {
					log.Error(err, fmt.Sprintf("Failed to create VM %s.", rctx.Machine.Name))
				}
				return reconcile.Result{RequeueAfter: requeueAfter}, nil
			}
			log.Error(err, fmt.Sprintf("Failed to create VM %s.", rctx.Machine.Name))
			return reconcile.Result{}, err
		}
	}
	if vm.ExtId == nil {
		err := fmt.Errorf("VM %s has a nil ExtId", rctx.Machine.Name)
		log.Error(err, "unexpected nil VM UUID")
		return reconcile.Result{}, err
	}
	log.V(1).Info(fmt.Sprintf("Found VM with name: %s, vmUUID: %s", rctx.Machine.Name, *vm.ExtId))

	// API errors are retried on the next loop without blocking VM provisioning progress.
	if err := r.addCustomAttributes(rctx, vm); err != nil {
		log.Error(err, fmt.Sprintf("Failed to add custom attributes to VM %s.", rctx.Machine.Name))
		return reconcile.Result{}, err
	}

	// Power-on is an explicit reconcile step after VM discovery/creation.
	if vm.PowerState == nil || *vm.PowerState != vmmconfig.POWERSTATE_ON {
		vm, err = r.powerOnVM(rctx, *vm.ExtId, rctx.Machine.Name, effectiveProject)
		if err != nil {
			if requeueAfter, ok := requeueAfterFromError(err); ok {
				log.Info(fmt.Sprintf("Power-on deferred for VM %s: %v", rctx.Machine.Name, err))
				return reconcile.Result{RequeueAfter: requeueAfter}, nil
			}
			log.Error(err, fmt.Sprintf("Failed to power on VM %s.", rctx.Machine.Name))
			return reconcile.Result{}, err
		}
	}

	// Set and sync VmUUID with SystemUUID to ensure consistency
	if err := r.syncVmUUID(rctx, *vm.ExtId); err != nil {
		log.Error(err, "Failed to sync VmUUID")
		return reconcile.Result{}, err
	}

	// Snapshot before checkFailureDomainStatus/checkVHADomainCategory mutate the object, so the
	// patchMachine call below has a valid pre-mutation baseline to diff against - see patchMachine.
	beforeFailureDomainAndVHACheck := rctx.NutanixMachine.DeepCopy()

	// Set the NutanixMachine.status.failureDomain if the Machine is created with failureDomain
	if err = r.checkFailureDomainStatus(rctx); err != nil {
		log.Error(err, "Failed to check/set status.failureDomain")
		return reconcile.Result{}, err
	}

	// In case of the Metro use case, make sure the VM has one and only one category with the
	// vHADomain key "k8s-vha-native-site".
	if err = r.checkVHADomainCategory(rctx, vm); err != nil {
		log.Error(err, "Failed to check the VHADomainCategory for the VM")
		return reconcile.Result{}, err
	}

	log.V(1).Info(fmt.Sprintf("Patching machine post creation vmUUID: %s", rctx.NutanixMachine.Status.VmUUID))
	if err := r.patchMachine(rctx, beforeFailureDomainAndVHACheck); err != nil {
		errorMsg := fmt.Errorf("failed to patch NutanixMachine %s after creation: %w", rctx.NutanixMachine.Name, err)
		log.Error(errorMsg, "failed to patch")
		return reconcile.Result{}, errorMsg
	}

	log.Info(fmt.Sprintf("Assigning IP addresses to VM with name: %s, vmUUID: %s", rctx.NutanixMachine.Name, rctx.NutanixMachine.Status.VmUUID))
	if err := r.assignAddressesToMachine(rctx, vm); err != nil {
		if !errors.Is(err, errAddressesPending) {
			noteInfraAttempt(rctx, capxmetrics.OpAddressAssign, err, false)
		}
		errorMsg := fmt.Errorf("failed to assign addresses to VM %s with UUID %s: %w", rctx.Machine.Name, rctx.NutanixMachine.Status.VmUUID, err)
		log.Error(errorMsg, "failed to assign addresses")
		v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMAddressesAssignedCondition, infrav1.VMAddressesFailed, capiv1beta1.ConditionSeverityError, "%s", err.Error())
		v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
			Type:    string(infrav1.VMAddressesAssignedCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.VMAddressesFailed,
			Message: err.Error(),
		})
		return reconcile.Result{}, errorMsg
	}

	v1beta1conditions.MarkTrue(rctx.NutanixMachine, infrav1.VMAddressesAssignedCondition)
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:   string(infrav1.VMAddressesAssignedCondition),
		Status: metav1.ConditionTrue,
		Reason: infrav1.Succeeded,
	})

	observeMachineProvision(rctx.NutanixMachine, capxmetrics.ResultSuccess)
	rctx.NutanixMachine.Status.Ready = true
	log.V(1).Info(fmt.Sprintf("Created VM %s for cluster %s, update NutanixMachine spec.providerID to %s, and machinespec %+v, vmUuid: %s",
		rctx.Machine.Name, rctx.NutanixCluster.Name, rctx.NutanixMachine.Spec.ProviderID,
		rctx.NutanixMachine, rctx.NutanixMachine.Status.VmUUID))
	return reconcile.Result{}, nil
}

// ensureBootstrapRef checks that the bootstrap data reference is populated on
// the NutanixMachine. Returns true when the ref is ready and reconciliation
// can proceed, or false when the caller should return early and wait.
func (r *NutanixMachineReconciler) ensureBootstrapRef(rctx *nctx.MachineContext) bool {
	log := ctrl.LoggerFrom(rctx.Context)

	if rctx.NutanixMachine.Spec.BootstrapRef != nil {
		return true
	}

	if rctx.Machine.Spec.Bootstrap.DataSecretName == nil {
		controlPlaneInitialized := rctx.Cluster.Status.Initialization.ControlPlaneInitialized != nil && *rctx.Cluster.Status.Initialization.ControlPlaneInitialized
		if !nctx.IsControlPlaneMachine(rctx.NutanixMachine) && !controlPlaneInitialized {
			log.Info("Waiting for the control plane to be initialized")
			v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.ControlplaneNotInitialized, capiv1beta1.ConditionSeverityInfo, "")
			v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
				Type:   string(infrav1.VMProvisionedCondition),
				Status: metav1.ConditionFalse,
				Reason: infrav1.ControlplaneNotInitialized,
			})
		} else {
			v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.BootstrapDataNotReady, capiv1beta1.ConditionSeverityInfo, "")
			v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
				Type:   string(infrav1.VMProvisionedCondition),
				Status: metav1.ConditionFalse,
				Reason: infrav1.BootstrapDataNotReady,
			})
			log.Info("Waiting for bootstrap data to be available")
		}
		return false
	}

	rctx.NutanixMachine.Spec.BootstrapRef = &corev1.ObjectReference{
		APIVersion: "v1",
		Kind:       "Secret",
		Name:       *rctx.Machine.Spec.Bootstrap.DataSecretName,
		Namespace:  rctx.Machine.Namespace,
	}
	log.V(1).Info(fmt.Sprintf("Added the spec.bootstrapRef to NutanixMachine object: %v", rctx.NutanixMachine.Spec.BootstrapRef))
	return true
}

// syncVmUUID sets and synchronizes the NutanixMachine.Status.VmUUID with Machine.Status.NodeInfo.SystemUUID
// if available. The SystemUUID from the CAPI Machine is the source of truth as it comes from the actual node.
// If SystemUUID is not available, it falls back to using the provided vmExtId.
func (r *NutanixMachineReconciler) syncVmUUID(rctx *nctx.MachineContext, vmExtId string) error {
	log := ctrl.LoggerFrom(rctx.Context)

	targetUUID := vmExtId
	if rctx.Machine.Status.NodeInfo != nil && rctx.Machine.Status.NodeInfo.SystemUUID != "" {
		systemUUID := rctx.Machine.Status.NodeInfo.SystemUUID
		if _, err := uuid.Parse(systemUUID); err != nil {
			log.Error(err, fmt.Sprintf("Machine.Status.NodeInfo.SystemUUID is not a valid UUID: %s, falling back to vmExtId", systemUUID))
		} else {
			targetUUID = systemUUID
		}
	}

	// Update and patch if needed
	if rctx.NutanixMachine.Status.VmUUID != targetUUID {
		before := rctx.NutanixMachine.DeepCopy()
		rctx.NutanixMachine.Status.VmUUID = targetUUID
		log.Info("Updated NutanixMachine VmUUID status", "vmUUID", targetUUID)

		if err := r.patchMachine(rctx, before); err != nil {
			return fmt.Errorf("failed to patch NutanixMachine %s after setting VmUUID from %s: %w", rctx.NutanixMachine.Name, targetUUID, err)
		}
	}

	return nil
}

// checkFailureDomainStatus checks and sets the NutanixMachine.status.failureDomain if necessary
func (r *NutanixMachineReconciler) checkFailureDomainStatus(rctx *nctx.MachineContext) error {
	if rctx.Machine.Spec.FailureDomain == "" {
		return nil
	}

	fd := rctx.Machine.Spec.FailureDomain
	// Fetch the referent failure domain object
	fdSpec, err := r.getFailureDomainSpec(rctx, fd)
	if err != nil {
		return err
	}

	// Determine what PE to validate against:
	// - For Metro/MetroSite failure domains with recovery placement, validate against the active placement annotation
	// - Otherwise, validate against the native failure domain's PE
	//
	// metro.nutanix.com/active-placement-pe stores the PE cluster identifier (name or uuid string) where the VM
	// is actually placed when it differs from the native failure domain due to recovery/maintenance.
	//
	// Empty spec.cluster / spec.subnets inherit from the failure domain. That is the normal
	// metro/topology state (templates omit PE and subnet; topology can wipe CAPX copies).
	// Treat a field as a conflict only when it is set and disagrees.
	var clusterValidationErr string
	machineClusterSpecified := nutanixResourceIdentifierSpecified(rctx.NutanixMachine.Spec.Cluster)
	if machineClusterSpecified && rctx.NutanixMachine.Annotations != nil && rctx.NutanixMachine.Annotations[metroActivePlacementPEAnnotation] != "" {
		actualPE := rctx.NutanixMachine.Spec.Cluster.String()
		expectedPE := rctx.NutanixMachine.Annotations[metroActivePlacementPEAnnotation]
		if actualPE != expectedPE {
			clusterValidationErr = fmt.Sprintf(
				"NutanixMachine.spec.cluster=%s, expected annotation %q=%s",
				rctx.NutanixMachine.Spec.Cluster.DisplayString(),
				metroActivePlacementPEAnnotation,
				expectedPE,
			)
		}
	} else if machineClusterSpecified && !rctx.NutanixMachine.Spec.Cluster.EqualTo(&fdSpec.PrismElementCluster) {
		clusterValidationErr = fmt.Sprintf(
			"NutanixMachine.spec.cluster=%s, NutanixFailureDomain.spec.prismElementCluster=%s",
			rctx.NutanixMachine.Spec.Cluster.DisplayString(),
			fdSpec.PrismElementCluster.DisplayString(),
		)
	}

	// Validate the NutanixMachine machine spec is consistent with the expected configuration.
	// Metro sites use distinct Prism subnet objects per PE (different names/UUIDs) that share the
	// same L2/L3 network (layer, VLAN ID/VNI, CIDR). Identifier equality is therefore not a valid
	// metro check; when names differ, compare the resolved network keys instead.
	errMessages := []string{}
	if clusterValidationErr != "" {
		errMessages = append(errMessages, clusterValidationErr)
	}
	subnetMsg, err := r.checkFailureDomainSubnets(rctx, fd, fdSpec)
	if err != nil {
		return err
	}
	if subnetMsg != "" {
		errMessages = append(errMessages, subnetMsg)
	}
	if len(errMessages) > 0 {
		return fmt.Errorf(
			"the NutanixMachine is not consistent with the referenced NutanixFailureDomain %q: %s",
			rctx.Machine.Spec.FailureDomain,
			strings.Join(errMessages, "; "),
		)
	}

	// Set the NutanixMachine.status.failureDomain
	rctx.NutanixMachine.Status.FailureDomain = &fd

	return nil
}

func (r *NutanixMachineReconciler) checkFailureDomainSubnets(
	rctx *nctx.MachineContext,
	fdName string,
	fdSpec *infrav1.NutanixFailureDomainSpec,
) (string, error) {
	// Empty spec.subnets inherit from the failure domain (topology/metro templates omit them).
	if len(rctx.NutanixMachine.Spec.Subnets) == 0 {
		return "", nil
	}
	if resourceIdsEquals(rctx.NutanixMachine.Spec.Subnets, fdSpec.Subnets) {
		return "", nil
	}

	metroFD := isNutanixMetroFailureDomain(fdName) || isNutanixMetroSiteFailureDomain(fdName)
	if !metroFD {
		return fmt.Sprintf(
			"NutanixMachine.spec.subnets=%v, NutanixFailureDomain.spec.subnets=%v",
			rctx.NutanixMachine.Spec.Subnets,
			fdSpec.Subnets,
		), nil
	}

	match, machineKeys, fdKeys, err := services.MetroSubnetsMatch(
		rctx.Context,
		rctx.ConvergedClient,
		rctx.NutanixMachine.Spec.Subnets,
		fdSpec.Subnets,
		rctx.NutanixMachine.Spec.Cluster,
		fdSpec.PrismElementCluster,
	)
	if err != nil {
		return "", err
	}
	if match {
		return "", nil
	}
	return fmt.Sprintf(
		"NutanixMachine.spec.subnets network=%v, NutanixFailureDomain.spec.subnets network=%v",
		machineKeys,
		fdKeys,
	), nil
}

// checkVHADomainCategory enforces the implicit contract that a Metro VM carries one and only one
// category with the vHADomain key "k8s-vha-native-site". This contract is relied on by CSI and NKP
// for k8s-HA. It is a no-op when the Machine is not configured with a NutanixMetro/NutanixMetroSite
// failureDomain.
func (r *NutanixMachineReconciler) checkVHADomainCategory(rctx *nctx.MachineContext, vm *vmmconfig.Vm) error {
	if !isNutanixMetroFailureDomain(rctx.Machine.Spec.FailureDomain) &&
		!isNutanixMetroSiteFailureDomain(rctx.Machine.Spec.FailureDomain) {
		return nil
	}

	count, err := countVMVHADomainCategories(rctx, r.Client, vm)
	if err != nil {
		return err
	}

	if count != 1 {
		return fmt.Errorf(
			"the Metro VM %s must have one and only one category with the vHADomain key %q from the cluster's vHADomain, but found %d",
			rctx.Machine.Name, VHADomainDefaultCategoryKey, count,
		)
	}

	return nil
}

func (r *NutanixMachineReconciler) getFailureDomainSpec(rctx *nctx.MachineContext, fdName string) (*infrav1.NutanixFailureDomainSpec, error) {
	failureDomainName := rctx.Machine.Spec.FailureDomain

	// handling the NutanixMetro failure domain
	if isNutanixMetroFailureDomain(failureDomainName) {
		return r.getMetroFailureDomainSpec(rctx, failureDomainName[len(metroFailureDomainPrefix):])
	}

	// handling the NutanixMetroSite failure domain
	if isNutanixMetroSiteFailureDomain(failureDomainName) {
		return r.getMetroSiteFailureDomainSpec(rctx, failureDomainName[len(metroSiteFailureDomainPrefix):])
	}

	// TODO: @faiq -- to handle the legacy failure domains this function checks to see if fdName
	// is present in the legacy embedded field. if it is, we return a "dummy" spec for the new failure domain
	// CR with the subnets and cluster info
	if rctx.NutanixCluster != nil && len(rctx.NutanixCluster.Spec.FailureDomains) > 0 { //nolint:staticcheck // this handles old field
		failureDomain := GetLegacyFailureDomainFromNutanixCluster(failureDomainName, rctx.NutanixCluster)
		if failureDomain != nil {
			cluster := failureDomain.Cluster
			subnets := failureDomain.Subnets
			fdSpec := &infrav1.NutanixFailureDomainSpec{
				PrismElementCluster: cluster,
				Subnets:             subnets,
			}
			return fdSpec, nil
		}
	}
	// if the old field wasn't set or the failure domain name referenced isn't present there, we
	// can assume that it is refering to the new CRD so we make a get
	fdObj := &infrav1.NutanixFailureDomain{}
	fdKey := client.ObjectKey{Name: fdName, Namespace: rctx.NutanixMachine.Namespace}
	if err := r.Get(rctx.Context, fdKey, fdObj); err != nil {
		return nil, referentFetchError(fmt.Sprintf("failed to fetch the referent failure domain object %q", fdName), err)
	}
	return &fdObj.Spec, nil
}

func (r *NutanixMachineReconciler) validateFailureDomainSpec(rctx *nctx.MachineContext, fdSpec *infrav1.NutanixFailureDomainSpec, effectiveProject *nctx.ProjectInfo, resourceGroup *multidomainModels.ResourceGroup) error {
	// Validate the failure domain configuration.
	pe := fdSpec.PrismElementCluster
	peUUID, err := services.GetPEUUID(rctx.Context, rctx.ConvergedClient, resourceGroup, pe.Name, pe.UUID)
	if err != nil {
		return err
	}

	subnets := fdSpec.Subnets
	_, err = services.GetSubnetUUIDList(rctx.Context, rctx.ConvergedClient, subnets, peUUID, effectiveProject, rctx.PCVersion)
	if err != nil {
		return err
	}

	return nil
}

// getMetroFailureDomainSpec resolves a NutanixMetro failure domain to one of its two referenced
// NutanixFailureDomains, validating PE availability and deterministically selecting the preferred one
// via computeMetroPlacementIndex (greedy least-count, per-nodepool balancing).
func (r *NutanixMachineReconciler) getMetroFailureDomainSpec(rctx *nctx.MachineContext, metroName string) (*infrav1.NutanixFailureDomainSpec, error) {
	log := ctrl.LoggerFrom(rctx.Context)
	namespace := rctx.Machine.Namespace

	// Fetch the NutanixMetro and its referenced NutanixFailureDomain CRs
	metroObj, err := getNutanixMetroObject(rctx.Context, r.Client, metroName, namespace)
	if err != nil {
		return nil, err
	}

	// When the NutanixMachine's label "metro.nutanix.com/native-failuredomain" is set
	nativeFdName := ""
	if nativeFd, ok := rctx.NutanixMachine.Labels[metroNativeFailureDomainLabelKey]; ok {
		nativeFdName = nativeFd
	}

	fdCount := len(metroObj.Spec.FailureDomains)
	if fdCount == 0 {
		return nil, services.NewTerminalError(fmt.Sprintf("the NutanixMetro %s has no failureDomains", metroName))
	}

	fdObjs := make([]*infrav1.NutanixFailureDomain, fdCount)
	nativeIdx := -1
	for i, fdRef := range metroObj.Spec.FailureDomains {
		fdObj, err := getNutanixFailureDomainObject(rctx.Context, r.Client, fdRef.Name, namespace)
		if err != nil {
			return nil, err
		}
		fdObjs[i] = fdObj
		if nativeFdName != "" && nativeFdName == fdObj.Name {
			nativeIdx = i
		}
	}

	var idx int
	if nativeIdx >= 0 {
		// Placement was already decided on a previous reconcile (the native-failuredomain label is
		// set). Reuse that selection instead of re-balancing, and repopulate the reconcile Datastore
		// (preferred failureDomain + PE) so a VM (re)created on this reconcile still receives its
		// vHADomain category and metro custom attributes. We intentionally do NOT return early here:
		// the recovery-plan resolution and validation fallback below still run, so a machine whose
		// native PE is temporarily unhealthy is placed on the paired site for this reconcile instead
		// of being pinned to the unhealthy site until that PE recovers.
		idx = nativeIdx
		r.storeMetroPlacementSelection(rctx, fdObjs[idx])
	} else {
		// Select and patch the native failure domain before any Prism call. The lock makes this
		// machine's label visible to the next reconcile's uncached list.
		var err error
		idx, err = r.assignAndPersistMetroPlacement(rctx, metroName, fdObjs)
		if err != nil {
			return nil, err
		}
	}

	var selectedFd, remainingFd *infrav1.NutanixFailureDomain
	for i, fdObj := range fdObjs {
		if i == idx {
			selectedFd = fdObj
		} else {
			remainingFd = fdObj
		}
	}

	// Native placement is already persisted. Derive active placement for VM creation.
	placementFd, perr := r.resolveMetroPlacementFailureDomainFromRecoveryPlanJob(rctx, metroName, selectedFd, fdObjs)
	if perr != nil {
		log.Error(perr, "Failed to resolve Metro active placement from Recovery Plan Job, fallback to native selection", "metro", metroName)
		placementFd = selectedFd
	}
	if placementFd == nil {
		placementFd = selectedFd
	}

	// Metro failure domains always use the default project (nil effectiveProject and resourceGroup)
	if err := r.validateFailureDomainSpec(rctx, &placementFd.Spec, nil, nil); err != nil {
		log.Error(err, fmt.Sprintf("The selected failureDomain %s failed at validation. Try with the other failureDomain.", placementFd.Name))

		if remainingFd == nil {
			return nil, err
		}
		if err = r.validateFailureDomainSpec(rctx, &remainingFd.Spec, nil, nil); err != nil {
			log.Error(err, fmt.Sprintf("Both failureDomains of the NutanixMetro %s failed at validation.", metroName))
			return nil, err
		}
		placementFd = remainingFd
	}

	// Set MetroRecoveryPlacement status if VM is being placed on a different site than native
	r.setMetroRecoveryPlacementStatus(rctx, selectedFd, placementFd)

	return &placementFd.Spec, nil
}

// getMetroSiteFailureDomainSpec resolves a NutanixMetroSite failure domain to its preferred
// NutanixFailureDomain (falling back to the other on validation failure).
func (r *NutanixMachineReconciler) getMetroSiteFailureDomainSpec(rctx *nctx.MachineContext, metrositeName string) (*infrav1.NutanixFailureDomainSpec, error) {
	log := ctrl.LoggerFrom(rctx.Context)
	namespace := rctx.Machine.Namespace

	// Fetch the NutanixMetroSite and its referenced NutanixMetro and NutanixFailureDomain CRs
	metrositeObj, err := getNutanixMetroSiteObject(rctx.Context, r.Client, metrositeName, namespace)
	if err != nil {
		return nil, err
	}

	metroObj, err := getNutanixMetroObject(rctx.Context, r.Client, metrositeObj.Spec.MetroRef.Name, namespace)
	if err != nil {
		return nil, err
	}

	// Keep the MetroSite's groupNameLabel in the context Datastore. This must happen before the
	// native-failuredomain early-return below so a VM (re)created on a later reconcile still gets the
	// metro node-group custom attribute.
	if metrositeObj.Spec.GroupNameLabel != nil && *metrositeObj.Spec.GroupNameLabel != "" {
		if rctx.Datastore == nil {
			rctx.Datastore = map[string]*string{}
		}
		rctx.Datastore[nctx.MetroNodeGroupNameLabel] = metrositeObj.Spec.GroupNameLabel
	}

	// When the NutanixMachine's label "metro.nutanix.com/native-failuredomain" is set
	nativeFdName := ""
	if nativeFd, ok := rctx.NutanixMachine.Labels[metroNativeFailureDomainLabelKey]; ok {
		nativeFdName = nativeFd
	}

	var selectedFd, remainingFd *infrav1.NutanixFailureDomain
	for _, fdRef := range metroObj.Spec.FailureDomains {
		fdObj, err := getNutanixFailureDomainObject(rctx.Context, r.Client, fdRef.Name, namespace)
		if err != nil {
			return nil, err
		}

		// return the failureDomain spec if it is the native-failuredomain
		if nativeFdName == fdObj.Name {
			r.storeMetroPlacementSelection(rctx, fdObj)
			return &fdObj.Spec, nil
		}

		if fdObj.Name == metrositeObj.Spec.PreferredFailureDomain.Name {
			selectedFd = fdObj
		} else {
			remainingFd = fdObj
		}
	}

	if selectedFd == nil {
		return nil, fmt.Errorf("the NutanixMetroSite %s preferredFailureDomain %s is not in the NutanixMetro %s failureDomains", metrositeName, metrositeObj.Spec.PreferredFailureDomain.Name, metroObj.Name)
	}

	// Persist native placement semantics first, then derive active placement for VM creation.
	r.storeMetroPlacementSelection(rctx, selectedFd)
	placementFd, perr := r.resolveMetroPlacementFailureDomainFromRecoveryPlanJob(rctx, metroObj.Name, selectedFd, []*infrav1.NutanixFailureDomain{selectedFd, remainingFd})
	if perr != nil {
		log.Error(perr, "Failed to resolve MetroSite active placement from Recovery Plan Job, fallback to preferred failureDomain", "metrosite", metrositeName)
		placementFd = selectedFd
	}
	if placementFd == nil {
		placementFd = selectedFd
	}

	// The selected is the preferred/native failureDomain. Only when placement failed at validation, try the remaining one.
	// MetroSite failure domains always use the default project (nil effectiveProject and resourceGroup)
	if err = r.validateFailureDomainSpec(rctx, &placementFd.Spec, nil, nil); err != nil {
		log.Error(err, fmt.Sprintf("The preferred failureDomain %s failed at validation. Try with the other failureDomain.", placementFd.Name))

		if remainingFd == nil {
			return nil, err
		}
		if err = r.validateFailureDomainSpec(rctx, &remainingFd.Spec, nil, nil); err != nil {
			log.Error(err, fmt.Sprintf("Both failureDomains of the NutanixMetro %s failed at validation.", metroObj.Name))
			return nil, err
		}
		placementFd = remainingFd
	}

	// Set MetroRecoveryPlacement status if VM is being placed on a different site than native
	r.setMetroRecoveryPlacementStatus(rctx, selectedFd, placementFd)

	return &placementFd.Spec, nil
}

func (r *NutanixMachineReconciler) resolveMetroPlacementFailureDomainFromRecoveryPlanJob(
	rctx *nctx.MachineContext,
	metroName string,
	nativeFd *infrav1.NutanixFailureDomain,
	fdObjs []*infrav1.NutanixFailureDomain,
) (*infrav1.NutanixFailureDomain, error) {
	if rctx == nil || rctx.NutanixClient == nil || rctx.NutanixClient.V3 == nil || nativeFd == nil {
		return nil, nil
	}

	rpUUID, err := findMetroRecoveryPlanUUIDByFailureDomain(rctx, r.Client, metroName, nativeFd.Name)
	if err != nil {
		return nil, err
	}
	if rpUUID == "" {
		return nil, nil
	}

	latestJob, err := latestRecoveryPlanJob(rctx.Context, rctx.NutanixClient.V3, rpUUID)
	if err != nil {
		return nil, err
	}
	if latestJob == nil {
		// No job has run for this recovery plan. An explicitly unreachable native Prism Element
		// still cannot take the VM, so place it on the paired site. A lookup error or a missing
		// isAvailable field keeps the native site: callers place there when this returns nil.
		return pairedFailureDomainIfNativePEUnavailable(rctx, nativeFd, fdObjs), nil
	}

	activePEUUID := activePlacementPEUUIDFromRecoveryPlanJob(latestJob)
	if activePEUUID == "" {
		return nil, nil
	}

	for i := range fdObjs {
		fdObj := fdObjs[i]
		if fdObj == nil {
			continue
		}
		peUUID, err := resolveFailureDomainPEUUID(rctx, &fdObj.Spec)
		if err != nil {
			continue
		}
		if peUUID == activePEUUID {
			return fdObj, nil
		}
	}

	return nil, nil
}

// pairedFailureDomainIfNativePEUnavailable returns the other metro failure domain when the native
// Prism Element reports config.isAvailable == false. It returns nil when the site is available,
// availability is unset, the lookup fails, or there is no paired failure domain. Callers treat nil
// as "place on the native failure domain".
func pairedFailureDomainIfNativePEUnavailable(
	rctx *nctx.MachineContext,
	nativeFd *infrav1.NutanixFailureDomain,
	fdObjs []*infrav1.NutanixFailureDomain,
) *infrav1.NutanixFailureDomain {
	if rctx == nil || nativeFd == nil || rctx.ConvergedClient == nil {
		return nil
	}

	log := ctrl.LoggerFrom(rctx.Context)
	pe := nativeFd.Spec.PrismElementCluster
	peCluster, err := services.GetPEClusterByIdentifier(rctx.Context, rctx.ConvergedClient, pe.Name, pe.UUID)
	if err != nil {
		log.Error(err, "Failed to read native Prism Element availability with no Recovery Plan Job; keeping native placement", "failureDomain", nativeFd.Name)
		return nil
	}
	if peCluster == nil || peCluster.Config == nil || peCluster.Config.IsAvailable == nil || *peCluster.Config.IsAvailable {
		var isAvailable *bool
		if peCluster != nil && peCluster.Config != nil {
			isAvailable = peCluster.Config.IsAvailable
		}
		log.Info("Recovery Plan Job list is empty; keeping native placement",
			"failureDomain", nativeFd.Name,
			"prismElement", pe.String(),
			"isAvailable", isAvailable,
		)
		return nil
	}

	for _, fdObj := range fdObjs {
		if fdObj == nil || fdObj.Name == nativeFd.Name {
			continue
		}
		log.Info("Recovery Plan Job list is empty and native Prism Element is unavailable; placing on paired failure domain",
			"nativeFailureDomain", nativeFd.Name,
			"placementFailureDomain", fdObj.Name,
		)
		return fdObj
	}

	return nil
}

func findMetroRecoveryPlanUUIDByFailureDomain(
	mctx *nctx.MachineContext,
	ctlclient client.Client,
	metroName, failureDomainName string,
) (string, error) {
	vHADomains, err := getOwnedVHADomains(mctx.Context, ctlclient, mctx.NutanixCluster)
	if err != nil {
		return "", err
	}

	for _, vhaDomain := range vHADomains {
		if vhaDomain.Spec.MetroRef.Name != metroName {
			continue
		}
		for _, mg := range vhaDomain.Spec.MovementGroups {
			if mg.Name != clusterScopeMovementGroupName {
				continue
			}
			for i := range mg.CategoryRecoveryPlans {
				crp := mg.CategoryRecoveryPlans[i]
				if crp.FailureDomainRef.Name != failureDomainName {
					continue
				}
				if crp.RecoveryPlan.UUID != nil && *crp.RecoveryPlan.UUID != "" {
					return *crp.RecoveryPlan.UUID, nil
				}
				return "", nil
			}
		}
	}

	return "", nil
}

func latestRecoveryPlanJob(ctx context.Context, v3Client prismclientv3.Service, recoveryPlanUUID string) (*prismclientv3.RecoveryPlanJobIntentResponse, error) {
	kind := "recovery_plan_job"
	sortAttr := "start_time_secs"
	sortOrder := "DESCENDING"
	offset := int64(0)
	length := int64(1)
	filter := fmt.Sprintf("recovery_plan_uuid==%s", recoveryPlanUUID)

	resp, err := v3Client.ListRecoveryPlanJobs(ctx, &prismclientv3.DSMetadata{
		Kind:          &kind,
		SortAttribute: &sortAttr,
		SortOrder:     &sortOrder,
		Offset:        &offset,
		Length:        &length,
		Filter:        &filter,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil || len(resp.Entities) == 0 {
		return nil, nil
	}

	for i := range resp.Entities {
		job := resp.Entities[i]
		if job == nil || job.Status == nil || job.Status.Resources == nil || job.Status.Resources.RecoveryPlanReference == nil {
			continue
		}
		rpRef := job.Status.Resources.RecoveryPlanReference
		if rpRef.UUID == nil || *rpRef.UUID != recoveryPlanUUID {
			continue
		}
		return job, nil
	}

	return nil, nil
}

func activePlacementPEUUIDFromRecoveryPlanJob(job *prismclientv3.RecoveryPlanJobIntentResponse) string {
	if job == nil || job.Status == nil || job.Status.Resources == nil || job.Status.Resources.ExecutionParameters == nil {
		return ""
	}
	azList := job.Status.Resources.ExecutionParameters.RecoveryAvailabilityZoneList
	for i := range azList {
		az := azList[i]
		if az == nil {
			continue
		}
		for j := range az.ClusterReferenceList {
			clusterRef := az.ClusterReferenceList[j]
			if clusterRef != nil && clusterRef.UUID != nil && *clusterRef.UUID != "" {
				return *clusterRef.UUID
			}
		}
	}
	return ""
}

func resolveFailureDomainPEUUID(rctx *nctx.MachineContext, fdSpec *infrav1.NutanixFailureDomainSpec) (string, error) {
	pe := fdSpec.PrismElementCluster
	peCluster, err := services.GetPEClusterByIdentifier(rctx.Context, rctx.ConvergedClient, pe.Name, pe.UUID)
	if err != nil {
		return "", err
	}
	return ptr.Deref(peCluster.ExtId, ""), nil
}

// setMetroRecoveryPlacementStatus sets the active placement annotation and the
// MetroRecoveryPlacement condition when a VM is placed on a different site than its native
// failure domain due to maintenance or disaster recovery.
func (r *NutanixMachineReconciler) setMetroRecoveryPlacementStatus(
	rctx *nctx.MachineContext,
	nativeFd *infrav1.NutanixFailureDomain,
	placementFd *infrav1.NutanixFailureDomain,
) {
	log := ctrl.LoggerFrom(rctx.Context)

	// Only set recovery placement status if placement differs from native
	if nativeFd == nil || placementFd == nil || nativeFd.Name == placementFd.Name {
		return
	}

	// Set the active placement annotation.
	if rctx.NutanixMachine.Annotations == nil {
		rctx.NutanixMachine.Annotations = map[string]string{}
	}
	rctx.NutanixMachine.Annotations[metroActivePlacementPEAnnotation] = placementFd.Spec.PrismElementCluster.String()

	// Set the MetroRecoveryPlacement condition (v1beta1)
	v1beta1conditions.MarkTrue(rctx.NutanixMachine, infrav1.MetroRecoveryPlacementCondition)

	// Set the MetroRecoveryPlacement condition (v1beta2)
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:    string(infrav1.MetroRecoveryPlacementCondition),
		Status:  metav1.ConditionTrue,
		Reason:  infrav1.MetroRecoveryPlacementSiteMaintenanceReason,
		Message: fmt.Sprintf("Placed on paired site (%s) due to maintenance/disaster recovery activity on native site (%s)", placementFd.Name, nativeFd.Name),
	})

	log.Info("Set Metro recovery placement status: VM placed on paired site due to maintenance/disaster recovery",
		"nativeFailureDomain", nativeFd.Name,
		"nativePE", nativeFd.Spec.PrismElementCluster.String(),
		"placementFailureDomain", placementFd.Name,
		"placementPE", placementFd.Spec.PrismElementCluster.String(),
	)
}

// computeMetroPlacementIndex selects, for the machine being reconciled, the index into fdObjs
// (the metro's failureDomains) on which it should be placed. Pending machines are sorted by name
// and assigned greedy least-count. assignAndPersistMetroPlacement holds metroPlacementLocks across
// this read and the native-label patch, so a placement committed before a sibling existed is
// visible to the next reconcile. The lock is process-local.
//
//   - balancing is scoped to the machine's group (MachineSet, then MachineDeployment, then
//     MachinePool, or the control plane; see metroPlacementGroupKey), so each group is spread evenly
//     across the metro's failureDomains independently of the others. MachineSet is preferred over
//     MachineDeployment so a surge-first rolling upgrade balances the new generation independently of
//     the old one still being torn down (otherwise ties skew the new generation, e.g. 3-1).
//   - already-placed machines (carry the native-failuredomain label) seed per-FD counts, so the
//     result self-heals after uneven scale-downs.
//   - terminating machines are skipped so in-flight scale-downs free up their slot.
//   - the sibling list is read uncached (APIReader) so a label just patched under the placement
//     lock is visible, instead of a lagging informer cache.
//
// Ties (equal counts) are broken by failureDomain order in fdObjs.
func (r *NutanixMachineReconciler) computeMetroPlacementIndex(rctx *nctx.MachineContext, fdObjs []*infrav1.NutanixFailureDomain) (int, error) {
	fdIndex := make(map[string]int, len(fdObjs))
	for i, fdObj := range fdObjs {
		fdIndex[fdObj.Name] = i
	}
	counts := make([]int, len(fdObjs))

	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}

	// Resolve the nodepool of the machine being reconciled and map every sibling NutanixMachine to
	// its nodepool via the owning CAPI Machine (the authoritative carrier of the nodepool labels).
	groupKey := ""
	if rctx.Machine != nil {
		groupKey = metroPlacementGroupKey(rctx.Machine.Labels)
	}
	nmGroupKeys, err := r.metroMachineGroupKeys(rctx, reader)
	if err != nil {
		return 0, err
	}

	// NutanixMachines do not carry CAPI's nodepool labels (those live on the owning CAPI Machine),
	// so we cannot filter them server-side by nodepool. We list them cluster-scoped and restrict to
	// the current nodepool in-memory via nmGroupKeys (already filtered to the nodepool above).
	machineList := &infrav1.NutanixMachineList{}
	if err := reader.List(rctx.Context, machineList,
		client.InNamespace(rctx.NutanixCluster.Namespace),
		client.MatchingLabels{capiv1beta2.ClusterNameLabel: rctx.Cluster.Name},
	); err != nil {
		return 0, err
	}

	pending := make([]string, 0, len(machineList.Items))
	for i := range machineList.Items {
		nm := &machineList.Items[i]
		// only balance within the same nodepool (when the current machine's nodepool is known)
		if groupKey != "" && nm.Name != rctx.NutanixMachine.Name && nmGroupKeys[nm.Name] != groupKey {
			continue
		}
		// skip machines being deleted so the balancer reacts to in-flight scale-downs
		if !nm.DeletionTimestamp.IsZero() && nm.Name != rctx.NutanixMachine.Name {
			continue
		}
		if fdName, ok := nm.Labels[metroNativeFailureDomainLabelKey]; ok {
			if idx, tracked := fdIndex[fdName]; tracked {
				counts[idx]++
			}
			continue
		}
		pending = append(pending, nm.Name)
	}
	// Ensure the machine being reconciled participates even if the list does not include it yet.
	if !slices.Contains(pending, rctx.NutanixMachine.Name) {
		pending = append(pending, rctx.NutanixMachine.Name)
	}
	slices.Sort(pending)

	// Greedy least-count assignment over pending machines in name order; the slot computed when we
	// reach this machine is its placement. Ties resolve to the lowest failureDomain index.
	for _, name := range pending {
		idx := 0
		minCount := -1
		for i, c := range counts {
			if minCount < 0 || c < minCount {
				minCount = c
				idx = i
			}
		}
		if name == rctx.NutanixMachine.Name {
			return idx, nil
		}
		counts[idx]++
	}

	return 0, nil
}

// lockMetroPlacement serializes placement for one metro inside this process. The returned function
// releases the lock.
func (r *NutanixMachineReconciler) lockMetroPlacement(rctx *nctx.MachineContext, metroName string) func() {
	ns := ""
	clusterName := ""
	if rctx != nil && rctx.NutanixCluster != nil {
		ns = rctx.NutanixCluster.Namespace
		clusterName = rctx.NutanixCluster.Name
	}
	if ns == "" && rctx != nil && rctx.NutanixMachine != nil {
		ns = rctx.NutanixMachine.Namespace
	}
	key := ns + "/" + clusterName + "/" + metroName
	val, _ := r.metroPlacementLocks.LoadOrStore(key, &sync.Mutex{})
	mu := val.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// assignAndPersistMetroPlacement chooses a failure domain and patches the native placement labels
// before returning. The lock covers the uncached sibling list, the simulation, and the patch, and
// is released before the caller talks to Prism.
func (r *NutanixMachineReconciler) assignAndPersistMetroPlacement(rctx *nctx.MachineContext, metroName string, fdObjs []*infrav1.NutanixFailureDomain) (int, error) {
	unlock := r.lockMetroPlacement(rctx, metroName)
	defer unlock()

	idx, err := r.computeMetroPlacementIndex(rctx, fdObjs)
	if err != nil {
		return 0, err
	}
	if idx < 0 || idx >= len(fdObjs) || fdObjs[idx] == nil {
		return 0, fmt.Errorf("metro placement index %d is outside the failure domain list", idx)
	}
	if err := r.persistMetroNativePlacement(rctx, fdObjs[idx]); err != nil {
		return 0, err
	}
	return idx, nil
}

// persistMetroNativePlacement writes the native failure-domain labels before the deferred
// end-of-reconcile patch. The patch is applied to a copy so earlier in-memory changes stay on
// rctx.NutanixMachine. The resourceVersion is deliberately not copied back: client.MergeFrom
// patches do not carry the resourceVersion on their own, so the deferred end-of-reconcile patch
// has no stale-version problem. Copying the new version onto rctx.NutanixMachine would instead
// inject it into that merge diff as a precondition and make the later patch fail with a 409 once
// any earlier write (syncVmUUID, checkFailureDomainStatus, the conditions patch) bumped the
// version first.
func (r *NutanixMachineReconciler) persistMetroNativePlacement(rctx *nctx.MachineContext, selectedFd *infrav1.NutanixFailureDomain) error {
	patched := rctx.NutanixMachine.DeepCopy()
	if patched.Labels == nil {
		patched.Labels = map[string]string{}
	}
	patched.Labels[metroNativeFailureDomainLabelKey] = selectedFd.Name
	patched.Labels[metroNativePELabelKey] = selectedFd.Spec.PrismElementCluster.String()

	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return fmt.Errorf("failed to persist metro native placement for %s: %w", rctx.NutanixMachine.Name, err)
	}

	r.storeMetroPlacementSelection(rctx, selectedFd)
	return nil
}

// metroPlacementGroupOwnerLabels is the ordered list of CAPI owner labels used to attribute a machine
// to a balancing group, most specific first.
//
// MachineSet is intentionally preferred over MachineDeployment: during a surge-first rolling upgrade
// (the default MachineDeployment strategy, maxSurge=1/maxUnavailable=0) the replacement machine is
// created before the machine it supersedes is deleted. If we balanced by MachineDeployment, the
// not-yet-deleted old machines would keep the per-FD counts looking balanced and ties would keep
// resolving to the first FD, skewing the new generation (e.g. 3-1 instead of 2-2). Each rollout
// generation is its own MachineSet (distinct name), so scoping to MachineSet lets the new generation
// balance independently of the old one being torn down. In steady state a MachineDeployment has
// exactly one MachineSet, so this is equivalent to MachineDeployment scoping.
var metroPlacementGroupOwnerLabels = []string{
	capiv1beta2.MachineSetNameLabel,
	capiv1beta2.MachineDeploymentNameLabel,
	capiv1beta2.MachinePoolNameLabel,
}

// metroPlacementGroupLabel returns the single owner label (key, value) that identifies the balancing
// group a machine belongs to, most specific first (see metroPlacementGroupOwnerLabels), falling back
// to the control-plane label (whose value is conventionally empty). ok is false when the machine
// cannot be attributed to any group.
func metroPlacementGroupLabel(labels map[string]string) (key, value string, ok bool) {
	for _, k := range metroPlacementGroupOwnerLabels {
		if v, present := labels[k]; present && v != "" {
			return k, v, true
		}
	}
	if v, present := labels[capiv1beta2.MachineControlPlaneLabel]; present {
		return capiv1beta2.MachineControlPlaneLabel, v, true
	}
	return "", "", false
}

// metroPlacementGroupKey returns a stable string key identifying the machine's balancing group. Metro
// placement balances within a group rather than across the whole cluster. An empty string means the
// machine could not be attributed to a group (it is then balanced cluster-wide, preserving prior
// behavior).
func metroPlacementGroupKey(labels map[string]string) string {
	key, value, ok := metroPlacementGroupLabel(labels)
	switch {
	case !ok:
		return ""
	case value == "": // e.g. the control-plane label carries no value
		return key
	default:
		return key + "=" + value
	}
}

// metroPlacementGroupSelector returns the single label that scopes a List to the machine's balancing
// group. The second return value is false when the machine cannot be attributed to a group, in which
// case callers should fall back to a cluster-wide List.
func metroPlacementGroupSelector(labels map[string]string) (client.MatchingLabels, bool) {
	key, value, ok := metroPlacementGroupLabel(labels)
	if !ok {
		return nil, false
	}
	return client.MatchingLabels{key: value}, true
}

// metroMachineGroupKeys maps each NutanixMachine name to its nodepool key, resolved via the owning
// CAPI Machine (which carries the nodepool labels). The NutanixMachine name equals the Machine's
// infrastructureRef name. When the machine being reconciled is attributed to a nodepool, the CAPI
// Machine List is filtered server-side to that nodepool so we only fetch the siblings we actually
// balance against; otherwise we fall back to listing the whole cluster.
func (r *NutanixMachineReconciler) metroMachineGroupKeys(rctx *nctx.MachineContext, reader client.Reader) (map[string]string, error) {
	listOpts := []client.ListOption{
		client.InNamespace(rctx.NutanixCluster.Namespace),
		client.MatchingLabels{capiv1beta2.ClusterNameLabel: rctx.Cluster.Name},
	}
	if rctx.Machine != nil {
		if selector, ok := metroPlacementGroupSelector(rctx.Machine.Labels); ok {
			listOpts = append(listOpts, selector)
		}
	}

	machineList := &capiv1beta2.MachineList{}
	if err := reader.List(rctx.Context, machineList, listOpts...); err != nil {
		return nil, err
	}

	keys := make(map[string]string, len(machineList.Items))
	for i := range machineList.Items {
		m := &machineList.Items[i]
		if name := m.Spec.InfrastructureRef.Name; name != "" {
			keys[name] = metroPlacementGroupKey(m.Labels)
		}
	}
	return keys, nil
}

// storeMetroPlacementSelection records the selected preferred failureDomain and its PE in the
// reconcile Datastore and on the NutanixMachine labels for Metro/MetroSite VM placement.
func (r *NutanixMachineReconciler) storeMetroPlacementSelection(rctx *nctx.MachineContext, selectedFd *infrav1.NutanixFailureDomain) {
	if rctx.Datastore == nil {
		rctx.Datastore = map[string]*string{}
	}
	rctx.Datastore[nctx.MetroPreferredFailureDomainName] = ptr.To(selectedFd.Name)
	rctx.Datastore[nctx.MetroPreferredPE] = ptr.To(selectedFd.Spec.PrismElementCluster.String())

	if rctx.NutanixMachine.Labels == nil {
		rctx.NutanixMachine.Labels = map[string]string{}
	}
	rctx.NutanixMachine.Labels[metroNativeFailureDomainLabelKey] = selectedFd.Name
	rctx.NutanixMachine.Labels[metroNativePELabelKey] = selectedFd.Spec.PrismElementCluster.String()
}

func (r *NutanixMachineReconciler) validateMachineConfig(rctx *nctx.MachineContext, effectiveProject *nctx.ProjectInfo, resourceGroup *multidomainModels.ResourceGroup) error {
	log := ctrl.LoggerFrom(rctx.Context)
	fdName := rctx.Machine.Spec.FailureDomain
	if fdName != "" {
		log.WithValues("failureDomain", fdName)
		fdSpec, err := r.getFailureDomainSpec(rctx, fdName)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to get the failure domain %s", fdName))
			return err
		}
		if err := r.validateFailureDomainSpec(rctx, fdSpec, effectiveProject, resourceGroup); err != nil {
			log.Error(err, fmt.Sprintf("Failed to validate the failure domain %v", fdSpec))
			return err
		}
		// Update the NutanixMachine machine config based on the failure domain spec
		rctx.NutanixMachine.Spec.Cluster = fdSpec.PrismElementCluster
		rctx.NutanixMachine.Spec.Subnets = fdSpec.Subnets
		rctx.NutanixMachine.Status.FailureDomain = &fdName
		log.Info(fmt.Sprintf("Updated the NutanixMachine %s machine config from the failure domain %s configuration.", rctx.NutanixMachine.Name, fdName))
	}

	if len(rctx.NutanixMachine.Spec.Subnets) == 0 {
		return services.NewTerminalError(fmt.Sprintf("at least one subnet is needed to create the VM %s", rctx.NutanixMachine.Name))
	}
	if (rctx.NutanixMachine.Spec.Cluster.Name == nil || *rctx.NutanixMachine.Spec.Cluster.Name == "") &&
		(rctx.NutanixMachine.Spec.Cluster.UUID == nil || *rctx.NutanixMachine.Spec.Cluster.UUID == "") {
		return services.NewTerminalError(fmt.Sprintf("cluster name or uuid are required to create the VM %s", rctx.NutanixMachine.Name))
	}

	diskSize := rctx.NutanixMachine.Spec.SystemDiskSize
	// Validate disk size
	if diskSize.Cmp(minMachineSystemDiskSize) < 0 {
		diskSizeMib := services.GetMibValueOfQuantity(diskSize)
		minMachineSystemDiskSizeMib := services.GetMibValueOfQuantity(minMachineSystemDiskSize)
		return services.NewTerminalError(fmt.Sprintf("minimum systemDiskSize is %vMib but given %vMib", minMachineSystemDiskSizeMib, diskSizeMib))
	}

	// Only validate CPU and memory if VMProfile is not set
	if rctx.NutanixMachine.Spec.VMProfile == nil {
		memorySize := rctx.NutanixMachine.Spec.MemorySize
		// Validate memory size
		if memorySize.Cmp(minMachineMemorySize) < 0 {
			memorySizeMib := services.GetMibValueOfQuantity(memorySize)
			minMachineMemorySizeMib := services.GetMibValueOfQuantity(minMachineMemorySize)
			return services.NewTerminalError(fmt.Sprintf("minimum memorySize is %vMib but given %vMib", minMachineMemorySizeMib, memorySizeMib))
		}

		vcpusPerSocket := rctx.NutanixMachine.Spec.VCPUsPerSocket
		if vcpusPerSocket < int32(minVCPUsPerSocket) {
			return services.NewTerminalError(fmt.Sprintf("minimum vcpus per socket is %v but given %v", minVCPUsPerSocket, vcpusPerSocket))
		}

		vcpuSockets := rctx.NutanixMachine.Spec.VCPUSockets
		if vcpuSockets < int32(minVCPUSockets) {
			return services.NewTerminalError(fmt.Sprintf("minimum vcpu sockets is %v but given %v", minVCPUSockets, vcpuSockets))
		}
	}

	dataDisks := rctx.NutanixMachine.Spec.DataDisks
	if dataDisks != nil {
		if err := r.validateDataDisks(dataDisks); err != nil {
			return err
		}
	}

	return nil
}

func (r *NutanixMachineReconciler) validateDataDisks(dataDisks []infrav1.NutanixMachineVMDisk) error {
	errors := []error{}
	usedDeviceIndexByAdapter := make(map[string]map[int32]struct{})
	for _, disk := range dataDisks {

		if disk.DiskSize.Cmp(minMachineDataDiskSize) < 0 {
			diskSizeMib := services.GetMibValueOfQuantity(disk.DiskSize)
			minMachineDataDiskSizeMib := services.GetMibValueOfQuantity(minMachineDataDiskSize)
			errors = append(errors, fmt.Errorf("minimum data disk size is %vMib but given %vMib", minMachineDataDiskSizeMib, diskSizeMib))
		}

		if disk.DeviceProperties != nil {
			errors = validateDataDiskDeviceProperties(disk, errors)

			// DeviceIndex 0 means "unspecified" and is auto-assigned later, so we
			// only detect duplicates for explicitly set non-zero indexes.
			if disk.DeviceProperties.DeviceIndex != 0 {
				adapterType := string(disk.DeviceProperties.AdapterType)
				if _, ok := usedDeviceIndexByAdapter[adapterType]; !ok {
					usedDeviceIndexByAdapter[adapterType] = make(map[int32]struct{})
				}
				if _, ok := usedDeviceIndexByAdapter[adapterType][disk.DeviceProperties.DeviceIndex]; ok {
					errors = append(errors, fmt.Errorf("index '%d' is already in use", disk.DeviceProperties.DeviceIndex))
				} else {
					usedDeviceIndexByAdapter[adapterType][disk.DeviceProperties.DeviceIndex] = struct{}{}
				}
			}
		}

		if disk.DataSource != nil {
			errors = validateDataDiskDataSource(disk, errors)
		}

		if disk.StorageConfig != nil {
			errors = validateDataDiskStorageConfig(disk, errors)
		}
	}

	if len(errors) > 0 {
		// Spec mistakes are deterministic. A plain fmt.Errorf is ClassUnknown, which
		// isRetryableAPIError treats as retryable, so FailureMessage would never be set.
		return services.NewTerminalError(fmt.Sprintf("data disks validation errors: %v", errors))
	}

	return nil
}

func validateDataDiskStorageConfig(disk infrav1.NutanixMachineVMDisk, errors []error) []error {
	if disk.StorageConfig.StorageContainer != nil && disk.StorageConfig.StorageContainer.IsUUID() {
		if disk.StorageConfig.StorageContainer.UUID == nil {
			errors = append(errors, fmt.Errorf("name or uuid is required for storage container in data disk"))
		} else {
			if _, err := uuid.Parse(*disk.StorageConfig.StorageContainer.UUID); err != nil {
				errors = append(errors, fmt.Errorf("invalid UUID for storage container in data disk: %v", err))
			}
		}
	}

	if disk.StorageConfig.StorageContainer != nil &&
		disk.StorageConfig.StorageContainer.IsName() &&
		disk.StorageConfig.StorageContainer.Name == nil {
		errors = append(errors, fmt.Errorf("name or uuid is required for storage container in data disk"))
	}

	if disk.StorageConfig.DiskMode != infrav1.NutanixMachineDiskModeFlash && disk.StorageConfig.DiskMode != infrav1.NutanixMachineDiskModeStandard {
		errors = append(errors, fmt.Errorf("invalid disk mode %s for data disk", disk.StorageConfig.DiskMode))
	}
	return errors
}

func validateDataDiskDataSource(disk infrav1.NutanixMachineVMDisk, errors []error) []error {
	if disk.DataSource.Type == infrav1.NutanixIdentifierUUID && disk.DataSource.UUID == nil {
		errors = append(errors, fmt.Errorf("UUID is required for data disk with UUID source"))
	}

	if disk.DataSource.Type == infrav1.NutanixIdentifierName && disk.DataSource.Name == nil {
		errors = append(errors, fmt.Errorf("name is required for data disk with name source"))
	}
	return errors
}

func validateDataDiskDeviceProperties(disk infrav1.NutanixMachineVMDisk, errors []error) []error {
	validAdapterTypes := map[infrav1.NutanixMachineDiskAdapterType]bool{
		infrav1.NutanixMachineDiskAdapterTypeIDE:   false,
		infrav1.NutanixMachineDiskAdapterTypeSCSI:  false,
		infrav1.NutanixMachineDiskAdapterTypeSATA:  false,
		infrav1.NutanixMachineDiskAdapterTypePCI:   false,
		infrav1.NutanixMachineDiskAdapterTypeSPAPR: false,
	}

	switch disk.DeviceProperties.DeviceType {
	case infrav1.NutanixMachineDiskDeviceTypeDisk:
		validAdapterTypes[infrav1.NutanixMachineDiskAdapterTypeSCSI] = true
		validAdapterTypes[infrav1.NutanixMachineDiskAdapterTypePCI] = true
		validAdapterTypes[infrav1.NutanixMachineDiskAdapterTypeSPAPR] = true
		validAdapterTypes[infrav1.NutanixMachineDiskAdapterTypeSATA] = true
		validAdapterTypes[infrav1.NutanixMachineDiskAdapterTypeIDE] = true
	case infrav1.NutanixMachineDiskDeviceTypeCDRom:
		validAdapterTypes[infrav1.NutanixMachineDiskAdapterTypeIDE] = true
		validAdapterTypes[infrav1.NutanixMachineDiskAdapterTypePCI] = true
	default:
		errors = append(errors, fmt.Errorf("invalid device type %s for data disk", disk.DeviceProperties.DeviceType))
	}

	if !validAdapterTypes[disk.DeviceProperties.AdapterType] {
		errors = append(errors, fmt.Errorf("invalid adapter type %s for data disk", disk.DeviceProperties.AdapterType))
	}

	if disk.DeviceProperties.DeviceIndex < 0 {
		errors = append(errors, fmt.Errorf("invalid device index %d for data disk", disk.DeviceProperties.DeviceIndex))
	}
	return errors
}

// setFailureDomainCustomAttributes stamps failure-domain (any non-empty
// Machine.spec.failureDomain) and metro placement customAttributes
// (Metro/MetroSite only) on the VM.
func setFailureDomainCustomAttributes(rctx *nctx.MachineContext, vm *vmmconfig.Vm) {
	if rctx == nil || rctx.Machine == nil || vm == nil {
		return
	}

	fd := rctx.Machine.Spec.FailureDomain
	attrs := make([]string, 0, 3)

	if fd != "" {
		attrs = append(attrs, vmCustomAttributePrefix4FailureDomain+fd)
	}

	if isNutanixMetroSiteFailureDomain(fd) {
		if groupNameLabel := rctx.Datastore[nctx.MetroNodeGroupNameLabel]; groupNameLabel != nil && *groupNameLabel != "" {
			attrs = append(attrs, vmCustomAttributePrefix4MetroNodeGroupNameLabel+*groupNameLabel)
		}
	}

	if isNutanixMetroFailureDomain(fd) || isNutanixMetroSiteFailureDomain(fd) {
		if preferredPE := rctx.Datastore[nctx.MetroPreferredPE]; preferredPE != nil && *preferredPE != "" {
			attrs = append(attrs, vmCustomAttributePrefix4MetroPreferredPE+*preferredPE)
		}
	}

	if len(attrs) > 0 {
		vm.CustomAttributes = attrs
	}
}

// getOrMintVMCreationRequestID returns the idempotency key to use for the VM Create call.
// If the NutanixMachine doesn't already have one recorded, a new UUID is minted and durably
// persisted as an annotation before this returns, so every later reconcile of this object -
// including one that races immediately behind this one, or one that resumes after a
// controller restart - reuses the exact same key. Reusing it turns a retried Create into a
// no-op that returns the original task's result instead of creating a second VM.
//
// It is stored as an annotation rather than in status because clusterctl move drops status
// on Create for objects with the status subresource enabled, while metadata (including
// annotations) passes through unchanged - see the Spec.ProviderID fallback in GetVMUUID for
// the same reasoning applied to the VM's identity itself.
func (r *NutanixMachineReconciler) getOrMintVMCreationRequestID(rctx *nctx.MachineContext) (string, error) {
	if requestID := rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation]; requestID != "" {
		return requestID, nil
	}

	// Patch a copy, not rctx.NutanixMachine. The client overwrites the object it is given
	// with the API server's response, which would discard every change made in memory
	// earlier in this reconcile that is not persisted yet (the finalizer, spec.bootstrapRef).
	// Those stay on rctx.NutanixMachine and are persisted by the deferred patch in Reconcile.
	requestID := uuid.NewString()
	patched := rctx.NutanixMachine.DeepCopy()
	if patched.Annotations == nil {
		patched.Annotations = map[string]string{}
	}
	patched.Annotations[VMCreationRequestIDAnnotation] = requestID

	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return "", fmt.Errorf("failed to persist vm creation request id: %w", err)
	}

	if rctx.NutanixMachine.Annotations == nil {
		rctx.NutanixMachine.Annotations = map[string]string{}
	}
	rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation] = requestID

	return requestID, nil
}

// persistFailedVMCreateBackoff records a confirmed create failure and clears the
// create request-id in one patch. A non-nil retryAt arms the durable backoff;
// a nil retryAt means retries are exhausted and must not schedule another create.
// Clearing the request-id without the backoff annotation would let a watch-triggered
// reconcile mint a new id and CreateVm again immediately.
func (r *NutanixMachineReconciler) persistFailedVMCreateBackoff(rctx *nctx.MachineContext, retryAt *time.Time, failureCount int) error {
	patched := rctx.NutanixMachine.DeepCopy()
	if patched.Annotations == nil {
		patched.Annotations = map[string]string{}
	}
	delete(patched.Annotations, VMCreationRequestIDAnnotation)
	delete(patched.Annotations, VMCreationTaskIDAnnotation)
	patched.Annotations[VMCreateFailureCountAnnotation] = strconv.Itoa(failureCount)
	if retryAt != nil {
		patched.Annotations[VMCreateRetryAfterAnnotation] = retryAt.UTC().Format(time.RFC3339)
	} else {
		delete(patched.Annotations, VMCreateRetryAfterAnnotation)
	}

	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return err
	}

	if rctx.NutanixMachine.Annotations == nil {
		rctx.NutanixMachine.Annotations = map[string]string{}
	}
	delete(rctx.NutanixMachine.Annotations, VMCreationRequestIDAnnotation)
	delete(rctx.NutanixMachine.Annotations, VMCreationTaskIDAnnotation)
	rctx.NutanixMachine.Annotations[VMCreateFailureCountAnnotation] = strconv.Itoa(failureCount)
	if retryAt != nil {
		rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation] = retryAt.UTC().Format(time.RFC3339)
	} else {
		delete(rctx.NutanixMachine.Annotations, VMCreateRetryAfterAnnotation)
	}
	return nil
}

// clearVMCreateRetryAfter removes an expired or obsolete create backoff annotation.
func (r *NutanixMachineReconciler) clearVMCreateRetryAfter(rctx *nctx.MachineContext) error {
	if rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation] == "" {
		return nil
	}

	patched := rctx.NutanixMachine.DeepCopy()
	delete(patched.Annotations, VMCreateRetryAfterAnnotation)
	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return err
	}
	delete(rctx.NutanixMachine.Annotations, VMCreateRetryAfterAnnotation)
	return nil
}

// clearVMCreateRecoveryAnnotations removes the backoff and failure-count annotations
// after a VM is adopted or created. clearVMCreateRetryAfter leaves the count in place
// so an expired backoff does not reset the attempt budget.
func (r *NutanixMachineReconciler) clearVMCreateRecoveryAnnotations(rctx *nctx.MachineContext) error {
	if rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation] == "" &&
		rctx.NutanixMachine.Annotations[VMCreateFailureCountAnnotation] == "" {
		return nil
	}

	patched := rctx.NutanixMachine.DeepCopy()
	delete(patched.Annotations, VMCreateRetryAfterAnnotation)
	delete(patched.Annotations, VMCreateFailureCountAnnotation)
	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return err
	}
	delete(rctx.NutanixMachine.Annotations, VMCreateRetryAfterAnnotation)
	delete(rctx.NutanixMachine.Annotations, VMCreateFailureCountAnnotation)
	return nil
}

// setVMProvisionedTaskFailedCondition records a Prism create task failure.
// Attempts below maxFailedVMCreateAttempts leave failureReason unset so reconcile
// continues after the backoff. The final attempt is terminal; the caller sets
// failureReason, which stops reconcileNormal.
func setVMProvisionedTaskFailedCondition(rctx *nctx.MachineContext, attempt int, retryAfter time.Duration, createErr error) {
	var msg string
	if attempt >= maxFailedVMCreateAttempts {
		msg = fmt.Sprintf("Prism VM create failed %d times; not retrying: %v", attempt, createErr)
	} else {
		msg = fmt.Sprintf("Prism VM create failed (attempt %d/%d); will retry after %s: %v", attempt, maxFailedVMCreateAttempts, retryAfter, createErr)
	}
	markVMProvisionedTaskFailed(rctx, msg)
}

func markVMProvisionedTaskFailed(rctx *nctx.MachineContext, msg string) {
	v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.VMProvisionedTaskFailed, capiv1beta1.ConditionSeverityError, "%s", msg)
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:    string(infrav1.VMProvisionedCondition),
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.VMProvisionedTaskFailed,
		Message: msg,
	})
}

// handleFailedVMCreate decides what a failed VM create means, whether it failed
// synchronously or as a Prism task polled on a later reconcile:
//   - ClassTerminal: set failureReason; no adopt and no sticky backoff. A failed task
//     may still have left a partial VM, so its identity is recorded for delete.
//   - ClassAccepted: adopt the VM Prism says exists, otherwise set failureReason.
//   - otherwise: adopt a VM left behind by the failed task, otherwise arm the sticky backoff.
//
// The create task id is cleared only once one of these outcomes is recorded. A lookup
// or patch error keeps it, so the next reconcile re-polls the failed task and retries.
func (r *NutanixMachineReconciler) handleFailedVMCreate(rctx *nctx.MachineContext, err error, projectExtID *string) (*vmmconfig.Vm, error) {
	if isGPUShortage(rctx, err) {
		// The GPU was taken after GetGPUList picked it: wait for one like #826 does
		// for a GPU list with none free, instead of failing terminally.
		adopted, adoptErr := r.adoptVMAfterFailedCreate(rctx, err, projectExtID)
		if adoptErr != nil {
			// The task annotation stays. The next poll must not record another sample.
			return nil, adoptErr
		}
		if adopted != nil {
			observeSettledPrismTask(err)
			return adopted, nil
		}
		// recoverNoAvailableGPUs settles the failed task once its patch drops the task id.
		return nil, r.recoverNoAvailableGPUs(rctx, fmt.Errorf("%w: %w", services.ErrNoAvailableGPUs, err), createErrorFailureReason, true)
	}
	switch services.ClassifyError(err) {
	case services.ClassTerminal:
		if isPrismTaskFailed(err) {
			if recordErr := r.recordVMLeftByFailedCreate(rctx, projectExtID); recordErr != nil {
				return nil, recordErr
			}
		}
		return nil, failTerminalVMCreate(rctx, err)
	case services.ClassAccepted:
		adopted, adoptErr := r.adoptVMAfterFailedCreate(rctx, err, projectExtID)
		if adoptErr != nil {
			// The task annotation stays. The next poll must not record another sample.
			return nil, adoptErr
		}
		if adopted != nil {
			observeSettledPrismTask(err)
			return adopted, nil
		}
		// Code said the VM exists. FindVM did not find it.
		clearVMCreationTaskID(rctx.NutanixMachine)
		observeSettledPrismTask(err)
		setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, err)
		return nil, err
	}
	adopted, adoptErr := r.adoptVMAfterFailedCreate(rctx, err, projectExtID)
	if adoptErr != nil {
		return nil, adoptErr
	}
	if adopted != nil {
		observeSettledPrismTask(err)
		return adopted, nil
	}
	return nil, r.recoverStickyFailedVMCreate(rctx, err)
}

// finishTerminalVMCreate persists the VM UUID, then marks the create terminal.
// A failed identity patch is returned as-is. The create task annotation stays, so the
// next reconcile polls the same task, retries the patch, and can still delete the VM.
func (r *NutanixMachineReconciler) finishTerminalVMCreate(rctx *nctx.MachineContext, vm *vmmconfig.Vm, pollErr error) error {
	if err := r.recordVMIdentity(rctx, vm); err != nil {
		return err
	}
	return failTerminalVMCreate(rctx, pollErr)
}

func failTerminalVMCreate(rctx *nctx.MachineContext, err error) error {
	clearVMCreationTaskID(rctx.NutanixMachine)
	observeSettledPrismTask(err)
	if isPrismTaskFailed(err) {
		markVMProvisionedTaskFailed(rctx, fmt.Sprintf("Prism VM create failed with a non-retryable error; not retrying: %v", err))
	}
	// failureReason may already be set by vmCreateFailure for sync errors.
	setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, err)
	return err
}

// recordVMLeftByFailedCreate records the identity of a VM a terminally failed create
// task left behind, without adopting it, so reconcileDelete can remove it. A lookup
// error is returned so the caller keeps the task id and re-polls instead of setting
// failureReason with a possibly orphaned VM. A patch error is only logged: the
// in-memory identity is persisted by the end-of-reconcile patch.
func (r *NutanixMachineReconciler) recordVMLeftByFailedCreate(rctx *nctx.MachineContext, projectExtID *string) error {
	if rctx.NutanixMachine.Status.VmUUID != "" {
		return nil
	}
	log := ctrl.LoggerFrom(rctx.Context)
	found, err := FindVM(rctx.Context, rctx.ConvergedClient, rctx.Machine, rctx.NutanixMachine, rctx.Machine.Name, projectExtID, rctx.PCVersion, nutanixV3Service(rctx))
	if err != nil {
		log.Error(err, "failed to look up VM after terminal Prism create task failure; keeping creation task id")
		return err
	}
	if found == nil {
		return nil
	}
	log.Info("Recording VM left by terminal Prism create task failure so delete can remove it",
		"vmUUID", ptr.Deref(found.ExtId, ""))
	if err := r.recordVMIdentity(rctx, found); err != nil {
		log.Error(err, "failed to record VM identity after terminal create task failure")
	}
	return nil
}

// adoptVMAfterFailedCreate re-reads Prism after a create failure that may have left a VM.
// Runs for Prism task failures and for ClassAccepted sync errors (e.g. 409 already exists).
// Terminal classifications skip adopt. A hit adopts that VM and leaves the request id in place.
// A lookup error also leaves the request id in place: clearing it without confirming
// the VM is absent can create a second VM once backoff expires.
func (r *NutanixMachineReconciler) adoptVMAfterFailedCreate(rctx *nctx.MachineContext, createErr error, projectExtID *string) (*vmmconfig.Vm, error) {
	class := services.ClassifyError(createErr)
	if class == services.ClassTerminal && !isGPUShortage(rctx, createErr) {
		return nil, nil
	}
	if class != services.ClassAccepted && !isPrismTaskFailed(createErr) {
		return nil, nil
	}

	log := ctrl.LoggerFrom(rctx.Context)
	found, err := FindVM(rctx.Context, rctx.ConvergedClient, rctx.Machine, rctx.NutanixMachine, rctx.Machine.Name, projectExtID, rctx.PCVersion, nutanixV3Service(rctx))
	if err != nil {
		log.Error(err, "failed to recheck VM after Prism create task failure; keeping creation request id")
		return nil, err
	}
	if found == nil {
		return nil, nil
	}

	log.Info("Adopting VM found after Prism create task failure; not clearing creation request id",
		"vmUUID", ptr.Deref(found.ExtId, ""))
	if clearErr := r.clearVMCreateRecoveryAnnotations(rctx); clearErr != nil {
		log.Error(clearErr, "failed to clear vm create recovery annotations after adopting VM from failed create")
	}
	if err := r.recordVMIdentity(rctx, found); err != nil {
		log.Error(err, "failed to patch NutanixMachine after adopting VM from failed create")
		return nil, err
	}
	clearVMCreationTaskID(rctx.NutanixMachine)
	markVMProvisioned(rctx)
	return found, nil
}

// recordVMIdentity persists the VM UUID and providerID. Delete finds the VM only
// through these fields, and the CAPI Machine matches its Node by providerID.
// The in-memory object is updated even when the patch fails so the end-of-reconcile
// patch retries it.
func (r *NutanixMachineReconciler) recordVMIdentity(rctx *nctx.MachineContext, vm *vmmconfig.Vm) error {
	if vm == nil || vm.ExtId == nil {
		return nil
	}
	patched := rctx.NutanixMachine.DeepCopy()
	patched.Spec.ProviderID = GenerateProviderID(*vm.ExtId)
	patched.Status.VmUUID = *vm.ExtId
	firstIdentity := rctx.NutanixMachine.Status.VmUUID == ""
	err := r.patchMachineCopy(rctx, patched)
	rctx.NutanixMachine.Spec.ProviderID = patched.Spec.ProviderID
	rctx.NutanixMachine.Status.VmUUID = patched.Status.VmUUID
	if err != nil {
		noteInfraAttempt(rctx, capxmetrics.OpMachinePatch, err, false)
		return err
	}
	if firstIdentity {
		recordInfraSuccess(capxmetrics.OpMachinePatch)
	}
	return nil
}

// recoverStickyFailedVMCreate arms a durable create backoff after a confirmed Prism
// task failure when no VM UUID is recorded and a post-failure lookup found no VM.
// The sticky request-id is cleared so the next attempt (after backoff) mints a fresh
// idempotency key instead of replaying the same FAILED task.
// The fourth confirmed failure sets failureReason and does not schedule another
// retry. Task error text is not classified.
func (r *NutanixMachineReconciler) recoverStickyFailedVMCreate(rctx *nctx.MachineContext, createErr error) error {
	if !isPrismTaskFailed(createErr) {
		return createErr
	}

	log := ctrl.LoggerFrom(rctx.Context)
	vmUUID, err := GetVMUUID(rctx.Machine, rctx.NutanixMachine)
	if err != nil {
		return createErr
	}
	if vmUUID != "" {
		// Identity already recorded — leave the request id alone; adopt/delete own it.
		// The failed task is settled, so a later reconcile must not re-poll it.
		log.Info("Prism create task failed but VM UUID is already set; not clearing creation request id",
			"vmUUID", vmUUID)
		clearVMCreationTaskID(rctx.NutanixMachine)
		observeSettledPrismTask(createErr)
		return createErr
	}

	failureCount := vmCreateFailureCount(rctx.NutanixMachine) + 1
	if failureCount >= maxFailedVMCreateAttempts {
		if persistErr := r.persistFailedVMCreateBackoff(rctx, nil, failureCount); persistErr != nil {
			return fmt.Errorf("failed to persist vm create failure count after failed create: %w (create error: %v)", persistErr, createErr)
		}
		terminalErr := fmt.Errorf("prism VM create failed %d times; not retrying: %w", failureCount, createErr)
		setVMProvisionedTaskFailedCondition(rctx, failureCount, 0, createErr)
		observeSettledPrismTask(createErr)
		setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, terminalErr)
		log.Info("Prism VM create exhausted retries; set failureReason",
			"attempts", failureCount,
			"failureReason", createErrorFailureReason)
		return terminalErr
	}

	retryAt := nowFunc().Add(failedVMCreateRetryAfter)
	if persistErr := r.persistFailedVMCreateBackoff(rctx, &retryAt, failureCount); persistErr != nil {
		return fmt.Errorf("failed to persist vm create backoff after failed create: %w (create error: %v)", persistErr, createErr)
	}

	setVMProvisionedTaskFailedCondition(rctx, failureCount, failedVMCreateRetryAfter, createErr)
	firstTaskSample := observeSettledPrismTask(createErr)

	log.Info("Armed VM create backoff after Prism create task failure; will retry with a new idempotency key",
		"attempt", failureCount,
		"maxAttempts", maxFailedVMCreateAttempts,
		"retryAfter", failedVMCreateRetryAfter.String(),
		"retryAt", retryAt.UTC().Format(time.RFC3339))
	// Attempts 1-3 are retryable task failures. The backoff requeue itself is not another attempt,
	// and neither is a stale-cache reconcile that settles the same failed task again.
	if firstTaskSample {
		noteInfraAttempt(rctx, capxmetrics.OpVMCreate, createErr, false)
	}
	return &delayedReconcileError{after: failedVMCreateRetryAfter, err: createErr}
}

// errIfVMCreateBackoffActive returns a delayed reconcile error when a previous Prism
// create failure is still within its backoff window. Callers must check this before
// minting a request-id or calling CreateVm.
func errIfVMCreateBackoffActive(rctx *nctx.MachineContext) error {
	remaining, ok := remainingVMCreateBackoff(rctx.NutanixMachine, nowFunc())
	if !ok {
		return nil
	}
	log := ctrl.LoggerFrom(rctx.Context)
	log.Info("VM create backoff in effect; skipping Prism create",
		"remaining", remaining.String(),
		"retryAt", rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation])
	return &delayedReconcileError{
		after: remaining,
		err:   fmt.Errorf("waiting %s before retrying VM create after previous Prism failure", remaining.Round(time.Second)),
	}
}

// GetOrCreateVM creates a VM and is invoked by the NutanixMachineReconciler
//
//nolint:gocognit // VM creation has multiple provider-specific setup steps.
func (r *NutanixMachineReconciler) getOrCreateVM(rctx *nctx.MachineContext, effectiveProject *nctx.ProjectInfo, resourceGroup *multidomainModels.ResourceGroup) (*vmmconfig.Vm, error) {
	var err error
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	vmName := rctx.Machine.Name
	convergedClient := rctx.ConvergedClient

	var effectiveProjectExtID *string
	if effectiveProject != nil {
		effectiveProjectExtID = effectiveProject.ExtID
	}

	// Check if the VM already exists
	vmFound, err := FindVM(ctx, convergedClient, rctx.Machine, rctx.NutanixMachine, vmName, effectiveProjectExtID, rctx.PCVersion, nutanixV3Service(rctx))
	if err != nil {
		log.Error(err, fmt.Sprintf("error occurred finding VM %s by name or uuid", vmName))
		noteInfraAttempt(rctx, capxmetrics.OpVMLookup, err, false)
		return nil, err
	}
	if vmFound == nil {
		recordCreateStepSuccess(rctx, capxmetrics.OpVMLookup)
	}

	// if VM exists
	if vmFound != nil {
		log.Info(fmt.Sprintf("vm %s found with UUID %s", ptr.Deref(vmFound.Name, vmName), rctx.NutanixMachine.Status.VmUUID))
		creationTaskID := rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation]
		if capxmetrics.ShouldRecordExistingVM(rctx.NutanixMachine.Status.VmUUID, creationTaskID) {
			capxmetrics.Default().RecordIdempotent(capxmetrics.ResourceNutanixMachine, capxmetrics.OpVMLookup, capxmetrics.ReasonExistingVM)
		}
		// QUEUED/RUNNING/CANCELING: do not adopt. Prism lists the VM before the
		// create task finishes. A terminal FAILED task sets failureReason. Any other
		// FAILED/CANCELED with a VM already listed is the #818 adopt path: record
		// this VM and leave the request-id in place.
		if taskID := rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation]; taskID != "" {
			log.Info(fmt.Sprintf("vm %s found while create task %s is recorded; polling task before adopting", vmName, taskID))
			polled, pollErr := r.pollPendingVMCreation(rctx, taskID)
			if isVMCreationInProgress(pollErr) {
				return nil, pollErr
			}
			if pollErr == nil {
				return polled, nil
			}
			// A GPU shortage is not terminal: adopt the listed VM, and power-on waits for a GPU.
			if isPrismTaskFailed(pollErr) && services.ClassifyError(pollErr) == services.ClassTerminal && !isGPUShortage(rctx, pollErr) {
				// Delete finds the VM only by the persisted UUID. Do not set FailureReason
				// until that patch succeeds, or reconcile stops and the VM is left in Prism.
				return nil, r.finishTerminalVMCreate(rctx, vmFound, pollErr)
			}
			if !isVMCreationTaskNotFound(pollErr) && !isPrismTaskFailed(pollErr) {
				return nil, pollErr
			}
			if isPrismTaskFailed(pollErr) {
				observeSettledPrismTask(pollErr)
			}
			clearVMCreationTaskID(rctx.NutanixMachine)
		}
		// An adopted VM no longer needs a create backoff or a failure count.
		if clearErr := r.clearVMCreateRecoveryAnnotations(rctx); clearErr != nil {
			log.Error(clearErr, "failed to clear vm create recovery annotations after adopting existing VM")
		}
		if err := r.recordVMIdentity(rctx, vmFound); err != nil {
			log.Error(err, "failed to patch NutanixMachine after adopting existing VM")
			return nil, err
		}
		markVMProvisioned(rctx)
		return vmFound, nil
	}

	// Honor durable create backoff before minting a request-id or calling CreateVm.
	if backoffErr := errIfVMCreateBackoffActive(rctx); backoffErr != nil {
		return nil, backoffErr
	}
	// Drop an expired or unparseable backoff annotation once create is allowed again.
	if clearErr := r.clearVMCreateRetryAfter(rctx); clearErr != nil {
		log.Error(clearErr, "failed to clear expired vm create retry-after before create")
		return nil, clearErr
	}

	log.Info(fmt.Sprintf("No existing VM found. Starting creation process of VM %s.", vmName))

	// Mint (or recall) the idempotency key before doing anything else, so it is durably
	// persisted ahead of the actual Create call below. See getOrMintVMCreationRequestID.
	requestID, err := r.getOrMintVMCreationRequestID(rctx)
	if err != nil {
		return nil, err
	}

	err = r.validateMachineConfig(rctx, effectiveProject, resourceGroup)
	if err != nil {
		// Failure-domain lookups can hit Prism and must stay retryable. Local spec
		// errors are terminalError so they still set FailureMessage.
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpMachineConfig, createErrorFailureReason, err)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpMachineConfig, err, false)
		}
		return nil, err
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpMachineConfig)

	peUUID, subnetUUIDs, err := r.GetSubnetAndPEUUIDs(rctx, effectiveProject, resourceGroup)
	if err != nil {
		log.Error(err, fmt.Sprintf("failed to get the config for VM %s.", vmName))
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpSubnetPE, createErrorFailureReason, err)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpSubnetPE, err, false)
		}
		return nil, err
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpSubnetPE)

	// Check if VMProfile is set
	if rctx.NutanixMachine.Spec.VMProfile != nil {
		return r.deployVMFromProfile(rctx, vmName, peUUID, subnetUUIDs, effectiveProject, requestID)
	}

	// Traditional VM creation path (without VMProfile)
	vm := &vmmconfig.Vm{
		Name:                  &vmName,
		MemorySizeBytes:       ptr.To(rctx.NutanixMachine.Spec.MemorySize.Value()),
		NumCoresPerSocket:     ptr.To(int(rctx.NutanixMachine.Spec.VCPUsPerSocket)),
		NumSockets:            ptr.To(int(rctx.NutanixMachine.Spec.VCPUSockets)),
		HardwareClockTimezone: ptr.To("UTC"),
	}

	// Set the metro placement customAttributes on the VM for Metro/MetroSite failure domains.
	setFailureDomainCustomAttributes(rctx, vm)

	// Set cluster reference
	vm.Cluster = vmmconfig.NewClusterReference()
	vm.Cluster.ExtId = &peUUID

	// Set Nics
	nics := make([]vmmconfig.Nic, len(subnetUUIDs))
	for idx, subnetUUID := range subnetUUIDs {
		vmNic := vmmconfig.NewNic()
		vmNic.NetworkInfo = vmmconfig.NewNicNetworkInfo()
		vmNic.NetworkInfo.Subnet = vmmconfig.NewSubnetReference()
		vmNic.NetworkInfo.Subnet.ExtId = &subnetUUID
		nics[idx] = *vmNic
	}
	vm.Nics = nics

	// Project-scoped categories only exist on PC 7.6+. Pass a nil project on older PC
	// versions so the category layer uses the non-project lookup, even when an explicit
	// (v3-resolved) project ext ID is present.
	var categoryProjectExtID *string
	if services.IsPCVersionHigherThan75(rctx.PCVersion) {
		categoryProjectExtID = effectiveProjectExtID
	}

	defaultCategoryIdentifiers := GetDefaultCAPICategoryIdentifiers(rctx.Cluster.Name)
	if _, err := GetOrCreateCategoriesForProject(ctx, rctx.ConvergedClient, defaultCategoryIdentifiers, categoryProjectExtID); err != nil {
		errorMsg := fmt.Errorf("error occurred while creating category spec for vm %s: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpCategory, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpCategory, errorMsg, false)
		}
		if cerr := r.markClusterCategoryCreationFailed(rctx, errorMsg); cerr != nil {
			log.Error(cerr, "failed to mark ClusterCategoryCreatedCondition=False on NutanixCluster; continuing")
		}
		return nil, errorMsg
	}
	if err := r.markClusterCategoryCreated(rctx); err != nil {
		log.Error(err, "failed to mark ClusterCategoryCreatedCondition on NutanixCluster; continuing")
	}

	// Set categories on VM
	categoryIdentifiers, err := r.getMachineCategoryIdentifiers(rctx)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while getting category identifiers for vm %s: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpCategory, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpCategory, errorMsg, false)
		}
		return nil, errorMsg
	}

	categoryReferences, err := GetPrismReferencesOfCategoryIdentifiersForProject(
		ctx,
		rctx.ConvergedClient,
		categoryIdentifiers,
		categoryProjectExtID,
	)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while creating category spec for vm %s: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpCategory, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpCategory, errorMsg, false)
		}
		return nil, errorMsg
	}
	vm.Categories = categoryReferences
	recordCreateStepSuccess(rctx, capxmetrics.OpCategory)

	// Set Project in VM Spec before creating VM
	err = r.addVMToProject(rctx, vm, effectiveProjectExtID)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while trying to add VM %s to project: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpProjectAssign, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpProjectAssign, errorMsg, false)
		}
		return nil, errorMsg
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpProjectAssign)

	// Get GPU list. Skip listing while a prior "no available GPUs" backoff is active
	// so CAPX does not hammer PE GPU list APIs on every reconcile.
	if err := errIfGPUWaitBackoffActive(rctx); err != nil {
		return nil, err
	}
	gpus, err := services.GetGPUList(ctx, convergedClient, rctx.NutanixMachine.Spec.GPUs, peUUID, rctx.PCVersion)
	if err != nil {
		return nil, r.handleGPUListError(rctx, vmName, err)
	}
	// Keep the wait count: a GPU listed as free can still be taken before create or
	// power-on (VMM-30804/VMM-31304), and those retries share the budget. Power-on clears it.
	if clearErr := r.clearGPUWaitRetryAfter(rctx); clearErr != nil {
		return nil, fmt.Errorf("failed to clear GPU wait backoff after resolving GPUs for VM %s: %w", vmName, clearErr)
	}
	vm.Gpus = gpus
	recordCreateStepSuccess(rctx, capxmetrics.OpGPU)

	disks, cdRoms, err := getDiskList(rctx, peUUID, effectiveProject, resourceGroup)
	if err != nil {
		errorMsg := fmt.Errorf("failed to get the disk list to create the VM %s: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpDisk, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpDisk, errorMsg, false)
		}
		return nil, errorMsg
	}
	vm.Disks = disks
	vm.CdRoms = cdRoms
	recordCreateStepSuccess(rctx, capxmetrics.OpDisk)

	if err := r.addGuestCustomizationToVM(rctx, vm); err != nil {
		errorMsg := fmt.Errorf("error occurred while adding guest customization to vm spec: %w", err)
		setInfraFailure(rctx, capxmetrics.OpGuestCustomization, createErrorFailureReason, errorMsg)
		return nil, errorMsg
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpGuestCustomization)

	// Set BootType in VM Spec before creating VM
	err = r.addBootTypeToVM(rctx, vm)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while adding boot type to vm spec: %w", err)
		setInfraFailure(rctx, capxmetrics.OpBootType, createErrorFailureReason, errorMsg)
		return nil, errorMsg
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpBootType)

	// Create the actual VM/Machine
	log.Info(fmt.Sprintf("Creating VM with name %s for cluster %s", vmName, rctx.NutanixCluster.Name))
	vm, err = createAndWaitForVM(v4Converged.WithRequestID(ctx, requestID), rctx, vm, vmName)
	if err != nil {
		return r.handleFailedVMCreate(rctx, err, effectiveProjectExtID)
	}

	if vm == nil || vm.ExtId == nil {
		return nil, fmt.Errorf("created VM %s returned a nil VM or ExtId; will retry to adopt it", vmName)
	}
	vmUuid := *vm.ExtId
	powerState := "UNKNOWN"
	if vm.PowerState != nil {
		powerState = vm.PowerState.GetName()
	}
	log.V(1).Info(fmt.Sprintf("Created VM %s. Got the vm UUID: %s, power state: %s", vmName, vmUuid, powerState))

	// set the VM UUID on the nutanix machine as soon as it is available. VM UUID can be used for cleanup in case of failure
	patched := rctx.NutanixMachine.DeepCopy()
	if patched.Annotations != nil {
		delete(patched.Annotations, VMCreateFailureCountAnnotation)
		delete(patched.Annotations, VMCreateRetryAfterAnnotation)
	}
	patched.Spec.ProviderID = GenerateProviderID(vmUuid)
	patched.Status.VmUUID = vmUuid

	if err := r.patchMachineCopy(rctx, patched); err != nil {
		log.Error(err, "failed to patch NutanixMachine after setting VmUUID")
		return nil, err
	}
	if rctx.NutanixMachine.Annotations != nil {
		delete(rctx.NutanixMachine.Annotations, VMCreateFailureCountAnnotation)
		delete(rctx.NutanixMachine.Annotations, VMCreateRetryAfterAnnotation)
	}
	rctx.NutanixMachine.Spec.ProviderID = patched.Spec.ProviderID
	rctx.NutanixMachine.Status.VmUUID = patched.Status.VmUUID

	markVMProvisioned(rctx)
	return vm, nil
}

// handleGPUListError wraps a GetGPUList failure for the create path.
//
// When matching GPUs are all in use, CAPX arms a durable wait (same shape as the
// sticky create backoff from #818): attempts below maxGPUWaitAttempts leave
// failureReason unset, set VMProvisioned=False/NoAvailableGPUs, and return a
// delayed reconcile error. The final attempt sets CreateError so MHC cannot
// recreate forever against the same shortage.
func (r *NutanixMachineReconciler) handleGPUListError(rctx *nctx.MachineContext, vmName string, err error) error {
	errorMsg := fmt.Errorf("failed to get the GPU list to create the VM %s: %w", vmName, err)
	if services.IsNoAvailableGPUs(err) {
		return r.recoverNoAvailableGPUs(rctx, errorMsg, createErrorFailureReason, false)
	}
	if clearErr := r.clearGPUWaitAnnotations(rctx); clearErr != nil {
		ctrl.LoggerFrom(rctx.Context).Error(clearErr, "failed to clear GPU wait annotations after non-wait GPU list error")
	}
	if !isRetryableAPIError(err) {
		setInfraFailure(rctx, capxmetrics.OpGPU, createErrorFailureReason, errorMsg)
	} else {
		noteInfraAttempt(rctx, capxmetrics.OpGPU, errorMsg, false)
	}
	return errorMsg
}

// recoverNoAvailableGPUs arms a durable GPU-wait backoff after matching GPUs are
// all in use. The fourth observation sets failureReason and does not schedule
// another wait. settleCreate is set when a VM create already failed for the GPU,
// so the create request id and task id are dropped in the same patch: reusing
// the request id would replay the failed task instead of creating again.
func (r *NutanixMachineReconciler) recoverNoAvailableGPUs(rctx *nctx.MachineContext, gpuErr error, failureReason string, settleCreate bool) error {
	log := ctrl.LoggerFrom(rctx.Context)
	failureCount := gpuWaitFailureCount(rctx.NutanixMachine) + 1

	if failureCount >= maxGPUWaitAttempts {
		if persistErr := r.persistGPUWaitBackoff(rctx, nil, failureCount, settleCreate); persistErr != nil {
			return fmt.Errorf("failed to persist GPU wait failure count: %w (gpu error: %v)", persistErr, gpuErr)
		}
		terminalErr := fmt.Errorf("no available GPUs after %d attempts; not retrying: %w", failureCount, gpuErr)
		setNoAvailableGPUsCondition(rctx, failureCount, 0, terminalErr)
		if settleCreate {
			observeSettledPrismTask(gpuErr)
		}
		setInfraFailure(rctx, capxmetrics.OpGPU, failureReason, terminalErr)
		log.Info("GPU wait exhausted retries; set failureReason",
			"attempts", failureCount,
			"failureReason", failureReason)
		return terminalErr
	}

	retryAt := nowFunc().Add(gpuWaitRetryAfter)
	if persistErr := r.persistGPUWaitBackoff(rctx, &retryAt, failureCount, settleCreate); persistErr != nil {
		return fmt.Errorf("failed to persist GPU wait backoff: %w (gpu error: %v)", persistErr, gpuErr)
	}
	setNoAvailableGPUsCondition(rctx, failureCount, gpuWaitRetryAfter, gpuErr)
	firstSample := true
	if settleCreate {
		// The failed create task was dropped in the patch above. A stale-cache reconcile
		// that re-polls that same task must not count another GPU attempt.
		firstSample = observeSettledPrismTask(gpuErr)
	}
	log.Info("Armed GPU wait backoff after no available GPUs; will retry",
		"attempt", failureCount,
		"maxAttempts", maxGPUWaitAttempts,
		"retryAfter", gpuWaitRetryAfter.String(),
		"retryAt", retryAt.UTC().Format(time.RFC3339))
	if firstSample {
		noteInfraAttempt(rctx, capxmetrics.OpGPU, gpuErr, false)
	}
	return &delayedReconcileError{after: gpuWaitRetryAfter, err: gpuErr}
}

func setNoAvailableGPUsCondition(rctx *nctx.MachineContext, attempt int, retryAfter time.Duration, gpuErr error) {
	var msg string
	if attempt >= maxGPUWaitAttempts {
		msg = fmt.Sprintf("no available GPUs after %d attempts; not retrying: %v", attempt, gpuErr)
	} else {
		msg = fmt.Sprintf("no available GPUs (attempt %d/%d); will retry after %s: %v", attempt, maxGPUWaitAttempts, retryAfter, gpuErr)
	}
	v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.NoAvailableGPUs, capiv1beta1.ConditionSeverityWarning, "%s", msg)
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:    string(infrav1.VMProvisionedCondition),
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.NoAvailableGPUs,
		Message: msg,
	})
}

// persistGPUWaitBackoff records a "no available GPUs" observation. retryAt nil
// means retries are exhausted (clear retry-after, keep the count). settleCreate
// also drops the create request id and task id; see recoverNoAvailableGPUs.
func (r *NutanixMachineReconciler) persistGPUWaitBackoff(rctx *nctx.MachineContext, retryAt *time.Time, failureCount int, settleCreate bool) error {
	apply := func(machine *infrav1.NutanixMachine) {
		if machine.Annotations == nil {
			machine.Annotations = map[string]string{}
		}
		machine.Annotations[GPUWaitFailureCountAnnotation] = strconv.Itoa(failureCount)
		if retryAt != nil {
			machine.Annotations[GPUWaitRetryAfterAnnotation] = retryAt.UTC().Format(time.RFC3339)
		} else {
			delete(machine.Annotations, GPUWaitRetryAfterAnnotation)
		}
		if settleCreate {
			delete(machine.Annotations, VMCreationRequestIDAnnotation)
			delete(machine.Annotations, VMCreationTaskIDAnnotation)
		}
	}

	patched := rctx.NutanixMachine.DeepCopy()
	apply(patched)
	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return err
	}
	apply(rctx.NutanixMachine)
	return nil
}

// clearGPUWaitRetryAfter removes an expired GPU wait backoff and keeps the count.
func (r *NutanixMachineReconciler) clearGPUWaitRetryAfter(rctx *nctx.MachineContext) error {
	if rctx.NutanixMachine.Annotations[GPUWaitRetryAfterAnnotation] == "" {
		return nil
	}
	patched := rctx.NutanixMachine.DeepCopy()
	delete(patched.Annotations, GPUWaitRetryAfterAnnotation)
	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return err
	}
	delete(rctx.NutanixMachine.Annotations, GPUWaitRetryAfterAnnotation)
	return nil
}

// clearGPUWaitAnnotations removes GPU wait backoff/count after the VM powers on
// with its GPUs, or a non-wait GPU list failure replaces the wait path.
func (r *NutanixMachineReconciler) clearGPUWaitAnnotations(rctx *nctx.MachineContext) error {
	if rctx.NutanixMachine.Annotations[GPUWaitRetryAfterAnnotation] == "" &&
		rctx.NutanixMachine.Annotations[GPUWaitFailureCountAnnotation] == "" {
		return nil
	}

	patched := rctx.NutanixMachine.DeepCopy()
	delete(patched.Annotations, GPUWaitRetryAfterAnnotation)
	delete(patched.Annotations, GPUWaitFailureCountAnnotation)
	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return err
	}
	delete(rctx.NutanixMachine.Annotations, GPUWaitRetryAfterAnnotation)
	delete(rctx.NutanixMachine.Annotations, GPUWaitFailureCountAnnotation)
	return nil
}

// errIfGPUWaitBackoffActive returns a delayed reconcile error when a previous
// "no available GPUs" observation is still within its backoff window.
func errIfGPUWaitBackoffActive(rctx *nctx.MachineContext) error {
	remaining, ok := remainingGPUWaitBackoff(rctx.NutanixMachine, nowFunc())
	if !ok {
		return nil
	}
	log := ctrl.LoggerFrom(rctx.Context)
	log.Info("GPU wait backoff in effect; skipping PE GPU list",
		"remaining", remaining.String(),
		"retryAt", rctx.NutanixMachine.Annotations[GPUWaitRetryAfterAnnotation])
	return &delayedReconcileError{
		after: remaining,
		err:   fmt.Errorf("%w: waiting %s before retrying GPU list", services.ErrNoAvailableGPUs, remaining.Round(time.Second)),
	}
}

func markVMProvisioned(rctx *nctx.MachineContext) {
	v1beta1conditions.MarkTrue(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:   string(infrav1.VMProvisionedCondition),
		Status: metav1.ConditionTrue,
		Reason: capiv1beta1.ProvisionedV1Beta2Reason,
	})
}

// createAndWaitForVM submits the VM creation task to Prism Central and checks its status once,
// without blocking the reconcile worker. Because the Create call carries a durable idempotency
// request-id (see getOrMintVMCreationRequestID), re-issuing it on a later reconcile returns the
// original task instead of creating a second VM, so it is safe to fire-and-requeue.
//
// Return contract:
//   - task SUCCEEDED: resolves and returns the created VM.
//   - task FAILED/CANCELED: returns an isPrismTaskFailed error without setting failureReason.
//     The task UUID stays on the machine; callers pass the error to handleFailedVMCreate,
//     which clears it once the outcome is recorded.
//   - task CANCELING, QUEUED/RUNNING, or status not yet observable: returns errVMCreationInProgress
//     so the caller requeues. The task UUID is stored on the machine for the next poll.
func createAndWaitForVM(ctx context.Context, rctx *nctx.MachineContext, vm *vmmconfig.Vm, vmName string) (*vmmconfig.Vm, error) {
	log := ctrl.LoggerFrom(ctx)
	convergedClient := rctx.ConvergedClient
	createOp, err := convergedClient.VMs.CreateAsync(ctx, vm)
	if err != nil {
		return nil, vmCreateFailure(rctx, vmName, err)
	}

	taskUUID := createOp.UUID()
	// Record the task before the status check. The deferred reconcile patch persists it when
	// this returns in progress, so the next reconcile can poll the task without CreateAsync.
	setVMCreationTaskID(rctx.NutanixMachine, taskUUID)
	markCreateSubmitted(rctx.NutanixMachine)

	// Check the task status a single time instead of blocking in a wait loop. The Operation's
	// own cached status is not advanced until Wait() runs, so query the task directly.
	task, err := convergedClient.Tasks.Get(ctx, taskUUID)
	if err != nil {
		// Treat a transient failure to read the task as "still in progress". The task UUID is
		// already on the machine, so the next reconcile polls it instead of creating again.
		// The Get failure is still an operation error. It is not a task state and has no duration.
		log.Info(fmt.Sprintf("failed to get VM creation task %s for VM %s; will requeue: %v", taskUUID, vmName, err))
		noteInfraAttempt(rctx, capxmetrics.OpVMCreate, err, false)
		return nil, errVMCreationInProgress
	}
	if task == nil || task.Status == nil {
		log.Info(fmt.Sprintf("VM creation task %s for VM %s has no status yet; will requeue", taskUUID, vmName))
		return nil, errVMCreationInProgress
	}

	switch *task.Status {
	case prismModels.TASKSTATUS_SUCCEEDED:
		// Task already succeeded; op.Wait returns immediately after resolving the affected
		// entities into VM objects. Drop the task annotation so a later reconcile does not
		// poll a finished task.
		createdVMs, err := waitForConvergedOperation(ctx, convergedClient, createOp)
		if err != nil {
			return nil, vmCreateFailure(rctx, vmName, err)
		}
		if len(createdVMs) != 1 || createdVMs[0] == nil {
			clearVMCreationTaskID(rctx.NutanixMachine)
			errorMsg := fmt.Errorf("failed to create VM %s: operation completed but expected exactly 1 VM, got %d", vmName, len(createdVMs))
			setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, errorMsg)
			return nil, errorMsg
		}
		clearVMCreationTaskID(rctx.NutanixMachine)
		if observeTerminalPrismTask(capxmetrics.OpVMCreate, task, capxmetrics.ResultSuccess) {
			recordInfraSuccess(capxmetrics.OpVMCreate)
		}
		return createdVMs[0], nil
	case prismModels.TASKSTATUS_CANCELING:
		// Not terminal. Recovery would clear the request-id and a later
		// reconcile could create a second VM while this task is still canceling.
		log.Info(fmt.Sprintf("VM creation task %s for VM %s is CANCELING; requeueing", taskUUID, vmName))
		return nil, errVMCreationInProgress
	case prismModels.TASKSTATUS_FAILED, prismModels.TASKSTATUS_CANCELED:
		// Do not observe the task here. The task id stays until handleFailedVMCreate
		// settles the outcome, and a lookup error keeps it for the next poll.
		var taskErr error
		if *task.Status == prismModels.TASKSTATUS_CANCELED {
			taskErr = fmt.Errorf("task %s was canceled: %w", taskUUID, converged.ErrTaskFailed)
		} else {
			taskErr = taskFailedErrorFromPrismTask(taskUUID, task)
		}
		taskErr = enrichTaskErrorWithFailedSubtasks(ctx, convergedClient, taskUUID, taskErr)
		return nil, withPrismTaskSample(fmt.Errorf("failed to create VM %s: %w", vmName, taskErr), capxmetrics.OpVMCreate, capxmetrics.ResultError, task)
	default:
		log.Info(fmt.Sprintf("VM creation task %s for VM %s is %s; requeueing to re-check on a later reconcile", taskUUID, vmName, task.Status.GetName()))
		return nil, errVMCreationInProgress
	}
}

// pollPendingVMCreation checks a previously submitted VM create task once.
//
// Return contract:
//   - task still QUEUED/RUNNING/CANCELING, or a transient Tasks.Get error: errVMCreationInProgress.
//   - task not found: errVMCreationTaskNotFound, with the annotation cleared.
//   - task FAILED/CANCELED: an isPrismTaskFailed error without failureReason. The annotation
//     is kept so a reconcile that errors before classifying re-polls the same task.
//     Callers classify it via handleFailedVMCreate (terminal, adopt, or sticky backoff),
//     which clears the annotation once the outcome is recorded.
//   - task SUCCEEDED: the created VM, with providerID and vmUUID set and the annotation cleared.
func (r *NutanixMachineReconciler) pollPendingVMCreation(rctx *nctx.MachineContext, taskUUID string) (*vmmconfig.Vm, error) {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	vmName := ""
	if rctx.Machine != nil {
		vmName = rctx.Machine.Name
	}

	task, err := rctx.ConvergedClient.Tasks.Get(ctx, taskUUID)
	if err != nil {
		if converged.IsNotFound(err) {
			// Same as delete: a missing task UUID falls through to VM lookup.
			// It is not a retryable vm_create failure.
			log.Info(fmt.Sprintf("VM creation task %s for VM %s was not found; falling back to VM lookup and create", taskUUID, vmName))
			clearVMCreationTaskID(rctx.NutanixMachine)
			return nil, errVMCreationTaskNotFound
		}
		log.Info(fmt.Sprintf("failed to get VM creation task %s for VM %s; will requeue: %v", taskUUID, vmName, err))
		noteInfraAttempt(rctx, capxmetrics.OpVMCreate, err, false)
		return nil, errVMCreationInProgress
	}
	if task == nil || task.Status == nil {
		log.Info(fmt.Sprintf("VM creation task %s for VM %s has no status yet; will requeue", taskUUID, vmName))
		return nil, errVMCreationInProgress
	}

	switch *task.Status {
	case prismModels.TASKSTATUS_SUCCEEDED:
		vm, err := r.vmFromSucceededCreateTask(rctx, task, vmName)
		if err != nil {
			return nil, err
		}
		if err := r.adoptCreatedVM(rctx, vm); err != nil {
			noteInfraAttempt(rctx, capxmetrics.OpMachinePatch, err, false)
			return nil, err
		}
		if observeTerminalPrismTask(capxmetrics.OpVMCreate, task, capxmetrics.ResultSuccess) {
			recordInfraSuccess(capxmetrics.OpVMCreate)
		}
		return vm, nil
	case prismModels.TASKSTATUS_CANCELING:
		log.Info(fmt.Sprintf("VM creation task %s for VM %s is CANCELING; requeueing", taskUUID, vmName))
		return nil, errVMCreationInProgress
	case prismModels.TASKSTATUS_FAILED, prismModels.TASKSTATUS_CANCELED:
		// Same contract as createAndWaitForVM: observe only after the outcome is settled.
		var taskErr error
		if *task.Status == prismModels.TASKSTATUS_CANCELED {
			taskErr = fmt.Errorf("task %s was canceled: %w", taskUUID, converged.ErrTaskFailed)
		} else {
			taskErr = taskFailedErrorFromPrismTask(taskUUID, task)
		}
		taskErr = enrichTaskErrorWithFailedSubtasks(ctx, rctx.ConvergedClient, taskUUID, taskErr)
		return nil, withPrismTaskSample(fmt.Errorf("failed to create VM %s: %w", vmName, taskErr), capxmetrics.OpVMCreate, capxmetrics.ResultError, task)
	default:
		log.Info(fmt.Sprintf("VM creation task %s for VM %s is %s; requeueing to re-check on a later reconcile", taskUUID, vmName, task.Status.GetName()))
		return nil, errVMCreationInProgress
	}
}

// vmFromSucceededCreateTask loads the VM referenced by a succeeded create task.
// Entity refs whose Rel is a non-VM type are ignored. An empty Rel is tried, and a
// not-found Get is skipped, matching Operation.Wait's handling of extra task entities.
func (r *NutanixMachineReconciler) vmFromSucceededCreateTask(rctx *nctx.MachineContext, task *prismModels.Task, vmName string) (*vmmconfig.Vm, error) {
	ctx := rctx.Context
	var found []*vmmconfig.Vm
	for _, extID := range vmExtIDsFromTask(task) {
		vm, err := rctx.ConvergedClient.VMs.Get(ctx, extID)
		if err != nil {
			if converged.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("failed to get VM %s created by task %s: %w", vmName, ptr.Deref(task.ExtId, ""), err)
		}
		if vm != nil {
			found = append(found, vm)
		}
	}
	if len(found) != 1 || found[0] == nil {
		// Do not SetFailureStatus. A succeeded create with no VM-typed entity
		// (wrong Rel, delayed entitiesAffected) still leaves a VM on PC. Clear
		// the task annotation so getOrCreateVM can FindVM-by-name and adopt.
		clearVMCreationTaskID(rctx.NutanixMachine)
		errorMsg := fmt.Errorf("failed to create VM %s: task %s completed but expected exactly 1 VM, got %d: %w", vmName, ptr.Deref(task.ExtId, ""), len(found), errVMCreationTaskNotFound)
		return nil, errorMsg
	}
	return found[0], nil
}

func vmExtIDsFromTask(task *prismModels.Task) []string {
	if task == nil {
		return nil
	}
	ids := make([]string, 0, len(task.EntitiesAffected))
	for _, ref := range task.EntitiesAffected {
		if ref.ExtId == nil || *ref.ExtId == "" {
			continue
		}
		if ref.Rel != nil && *ref.Rel != "" && !isVMTaskEntityRel(*ref.Rel) {
			continue
		}
		if slices.Contains(ids, *ref.ExtId) {
			continue
		}
		ids = append(ids, *ref.ExtId)
	}
	return ids
}

// adoptCreatedVM records the created VM on the NutanixMachine and drops the create-task annotation.
func (r *NutanixMachineReconciler) adoptCreatedVM(rctx *nctx.MachineContext, vm *vmmconfig.Vm) error {
	if vm == nil || vm.ExtId == nil {
		return fmt.Errorf("created VM has a nil VM or ExtId")
	}
	patched := rctx.NutanixMachine.DeepCopy()
	patched.Spec.ProviderID = GenerateProviderID(*vm.ExtId)
	patched.Status.VmUUID = *vm.ExtId
	if err := r.patchMachineCopy(rctx, patched); err != nil {
		return err
	}
	rctx.NutanixMachine.Spec.ProviderID = patched.Spec.ProviderID
	rctx.NutanixMachine.Status.VmUUID = patched.Status.VmUUID
	markVMProvisioned(rctx)
	clearVMCreationTaskID(rctx.NutanixMachine)
	recordInfraSuccess(capxmetrics.OpMachinePatch)
	return nil
}

func vmCreateFailure(rctx *nctx.MachineContext, vmName string, err error) error {
	wrapped := fmt.Errorf("failed to create VM %s: %w", vmName, err)
	switch services.ClassifyError(err) {
	case services.ClassAccepted:
		// Caller runs FindVM. Do not set failureReason yet.
		return wrapped
	case services.ClassTerminal:
		setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, wrapped)
		return wrapped
	default:
		// retriable / unknown: leave failureReason unset, but record the attempt
		noteInfraAttempt(rctx, capxmetrics.OpVMCreate, wrapped, false)
		return wrapped
	}
}

// deployVMFromProfile deploys a VM from a VM profile
func (r *NutanixMachineReconciler) deployVMFromProfile(rctx *nctx.MachineContext, vmName string, peUUID string, subnetUUIDs []string, effectiveProject *nctx.ProjectInfo, requestID string) (*vmmconfig.Vm, error) {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	convergedClient := rctx.ConvergedClient

	vmProfile, vmProfileUUID, err := r.getVMProfileForDeploy(rctx, vmName, effectiveProject)
	if err != nil {
		return nil, err
	}

	deployParams, err := r.buildDeployParamsFromProfile(rctx, vmName, peUUID, subnetUUIDs, vmProfile, effectiveProject)
	if err != nil {
		return nil, err
	}

	deployParamsJSON, err := json.MarshalIndent(deployParams, "", "  ")
	if err != nil {
		errorMsg := fmt.Errorf("failed to marshal deploy params: %w", err)
		setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		return nil, err
	}
	// Deploy VM from profile using DeployVmWithVmProfile. Pass the same
	// vm-creation request-id used for traditional CreateVm so retries replay
	// the original deploy instead of creating a duplicate VM.
	log.Info(fmt.Sprintf("Deploying VM with name %s from profile %s for cluster %s: %s", vmName, vmProfileUUID, rctx.NutanixCluster.Name, deployParamsJSON))
	vmOp, err := convergedClient.VMProfiles.DeployVmWithVmProfile(v4Converged.WithRequestID(ctx, requestID), vmProfileUUID, deployParams)
	if err != nil {
		errorMsg := fmt.Errorf("failed to deploy VM %s from profile %s. error: %w", vmName, vmProfileUUID, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpVMProfile, errorMsg, false)
		}
		return nil, errorMsg
	}

	// Wait for the operation to complete
	vmCreatedList, err := waitForConvergedOperation(ctx, convergedClient, vmOp)
	if err != nil {
		errorMsg := fmt.Errorf("failed to wait for VM %s deployment from profile %s. error: %w", vmName, vmProfileUUID, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpVMProfile, errorMsg, false)
		}
		return nil, errorMsg
	}
	if len(vmCreatedList) == 0 {
		errorMsg := fmt.Errorf("no VM returned from deployment operation for VM %s from profile %s", vmName, vmProfileUUID)
		setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		return nil, errorMsg
	}
	vm := vmCreatedList[0]

	if vm == nil || vm.ExtId == nil {
		return nil, fmt.Errorf("VM %s deployed from profile %s returned a nil VM or ExtId; will retry to adopt it", vmName, vmProfileUUID)
	}
	vmUuid := *vm.ExtId
	powerState := "UNKNOWN"
	if vm.PowerState != nil {
		powerState = vm.PowerState.GetName()
	}
	log.V(1).Info(fmt.Sprintf("Deployed VM %s from profile. Got the vm UUID: %s, power state: %s", vmName, vmUuid, powerState))

	// set the VM UUID on the nutanix machine as soon as it is available. VM UUID can be used for cleanup in case of failure
	rctx.NutanixMachine.Spec.ProviderID = GenerateProviderID(vmUuid)
	rctx.NutanixMachine.Status.VmUUID = vmUuid

	v1beta1conditions.MarkTrue(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:   string(infrav1.VMProvisionedCondition),
		Status: metav1.ConditionTrue,
		Reason: capiv1beta1.ProvisionedV1Beta2Reason,
	})
	return vm, nil
}

// addCustomAttributes sets custom attributes on the VM, including the provider ID.
// It is a no-op if the desired attributes are already present on the VM.
func (r *NutanixMachineReconciler) addCustomAttributes(rctx *nctx.MachineContext, vm *vmmconfig.Vm) error {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	convergedClient := rctx.ConvergedClient

	machineName := ""
	if rctx.Machine != nil {
		machineName = rctx.Machine.Name
	}
	vmName := ptr.Deref(vm.Name, machineName)

	if vm.ExtId == nil {
		return fmt.Errorf("cannot add custom attributes: VM %s has a nil ExtId", vmName)
	}

	if slices.ContainsFunc(vm.CustomAttributes, func(attr string) bool {
		return strings.HasPrefix(attr, vmCustomAttributePrefix4ProviderID)
	}) {
		log.V(1).Info(fmt.Sprintf("Custom attributes already present on VM %s, skipping update", vmName))
		return nil
	}

	vmUUID := *vm.ExtId
	desiredAttr := vmCustomAttributePrefix4ProviderID + vmUUID

	log.V(1).Info(fmt.Sprintf("Updating custom attributes on VM %s: %v", vmName, []string{desiredAttr}))
	_, err := convergedClient.VMs.AddVmCustomAttributes(ctx, vmUUID, []string{desiredAttr})
	if err != nil {
		errMsg := fmt.Errorf("failed to update custom attributes on VM %s with UUID %s: %w", vmName, vmUUID, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpCustomAttributes, createErrorFailureReason, errMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpCustomAttributes, errMsg, false)
		}
		return errMsg
	}
	recordInfraSuccess(capxmetrics.OpCustomAttributes)
	return nil
}

func (r *NutanixMachineReconciler) getVMProfileForDeploy(rctx *nctx.MachineContext, vmName string, effectiveProject *nctx.ProjectInfo) (*vmmconfig.VmProfile, string, error) {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	convergedClient := rctx.ConvergedClient

	log.Info(fmt.Sprintf("Validating VM profile for VM %s", vmName))
	vmProfile, err := services.GetVMProfile(ctx, convergedClient, *rctx.NutanixMachine.Spec.VMProfile, effectiveProject)
	if err != nil {
		errorMsg := fmt.Errorf("failed to validate VM profile for VM %s: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpVMProfile, errorMsg, false)
		}
		return nil, "", errorMsg
	}
	if vmProfile.ExtId == nil {
		errorMsg := fmt.Errorf("VM profile has no UUID")
		setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		return nil, "", errorMsg
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpVMProfile)
	vmProfileUUID := *vmProfile.ExtId
	log.Info(fmt.Sprintf("VM profile validated with UUID %s", vmProfileUUID))
	return vmProfile, vmProfileUUID, nil
}

func (r *NutanixMachineReconciler) buildDeployParamsFromProfile(
	rctx *nctx.MachineContext,
	vmName string,
	peUUID string,
	subnetUUIDs []string,
	vmProfile *vmmconfig.VmProfile,
	effectiveProject *nctx.ProjectInfo,
) (*vmmconfig.DeployVmFromVmProfileParams, error) {
	ctx := rctx.Context
	convergedClient := rctx.ConvergedClient

	// Create DeployVmFromVmProfileParams with only configurable fields
	// Note: CPU, memory, bootType, and GPUs come from the VM profile, so they're not in params
	deployParams := vmmconfig.NewDeployVmFromVmProfileParams()
	deployParams.VmName = &vmName
	deployParams.Cluster = vmmconfig.NewClusterReference()
	deployParams.Cluster.ExtId = &peUUID

	// Project-scoped categories only exist on PC 7.6+. Pass a nil project on older PC
	// versions so the category layer uses the non-project lookup, even when an explicit
	// (v3-resolved) project ext ID is present.
	var categoryProjectExtID *string
	if effectiveProject != nil {
		deployParams.ProjectExtId = effectiveProject.ExtID
		if services.IsPCVersionHigherThan75(rctx.PCVersion) {
			categoryProjectExtID = effectiveProject.ExtID
		}
		v1beta1conditions.MarkTrue(rctx.NutanixMachine, infrav1.ProjectAssignedCondition)
		v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
			Type:   string(infrav1.ProjectAssignedCondition),
			Status: metav1.ConditionTrue,
			Reason: infrav1.Succeeded,
		})
	}
	defaultCategoryIdentifiers := GetDefaultCAPICategoryIdentifiers(rctx.Cluster.Name)
	if _, err := GetOrCreateCategoriesForProject(ctx, convergedClient, defaultCategoryIdentifiers, categoryProjectExtID); err != nil {
		errorMsg := fmt.Errorf("error occurred while creating category spec for vm %s: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpVMProfile, errorMsg, false)
		}
		if cerr := r.markClusterCategoryCreationFailed(rctx, errorMsg); cerr != nil {
			ctrl.LoggerFrom(ctx).Error(cerr, "failed to mark ClusterCategoryCreatedCondition=False on NutanixCluster; continuing")
		}
		return nil, errorMsg
	}
	if err := r.markClusterCategoryCreated(rctx); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to mark ClusterCategoryCreatedCondition on NutanixCluster; continuing")
	}

	nics, err := r.buildDeployNicsFromProfile(rctx, vmName, subnetUUIDs, vmProfile, effectiveProject)
	if err != nil {
		return nil, err
	}
	deployParams.Nics = nics

	categoryIdentifiers, err := r.getMachineCategoryIdentifiers(rctx)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while getting category identifiers for vm %s: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpVMProfile, errorMsg, false)
		}
		return nil, errorMsg
	}

	categoryReferences, err := GetPrismReferencesOfCategoryIdentifiersForProject(
		ctx,
		convergedClient,
		categoryIdentifiers,
		categoryProjectExtID,
	)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while creating category spec for vm %s: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpVMProfile, errorMsg, false)
		}
		return nil, errorMsg
	}
	deployParams.Categories = make([]vmmconfig.CategoryReference, len(categoryReferences))
	for i, cat := range categoryReferences {
		deployParams.Categories[i] = vmmconfig.CategoryReference{ExtId: cat.ExtId}
	}

	// Note: GPUs come from the VM profile, so they're not in deploy params

	deployDisks, err := getVmProfileDeployDisks(rctx, effectiveProject)
	if err != nil {
		// Image lookup already recorded this failure. Recording it again as
		// vm_profile would count one disk error as two operation samples.
		return nil, fmt.Errorf("failed to get the disk list to create the VM %s: %w", vmName, err)
	}
	deployParams.Disks = deployDisks

	if err := r.addGuestCustomizationToDeployParams(rctx, deployParams); err != nil {
		errorMsg := fmt.Errorf("error occurred while adding guest customization to vm spec: %w", err)
		setInfraFailure(rctx, capxmetrics.OpVMProfile, createErrorFailureReason, errorMsg)
		return nil, err
	}

	return deployParams, nil
}

func (r *NutanixMachineReconciler) buildDeployNicsFromProfile(
	rctx *nctx.MachineContext,
	vmName string,
	subnetUUIDs []string,
	vmProfile *vmmconfig.VmProfile,
	effectiveProject *nctx.ProjectInfo,
) ([]vmmconfig.VmProfileDeployVmNic, error) {
	log := ctrl.LoggerFrom(rctx.Context)

	if vmProfile.VmConfiguration == nil || len(vmProfile.VmConfiguration.Nics) == 0 {
		// TODO: NICs can still be added after the VM is created
		log.Info("vmProfile has no NICs defined; cannot map vmProfileNicExtId")
		return nil, nil
	}
	profileNics := vmProfile.VmConfiguration.Nics
	for idx, profileNic := range profileNics {
		if profileNic.ExtId == nil || *profileNic.ExtId == "" {
			err := fmt.Errorf("vmProfile NIC extId missing for nic index %d", idx)
			setInfraFailure(rctx, capxmetrics.OpProfileNIC, createErrorFailureReason, err)
			return nil, err
		}
		if err := validateProfileNicBacking(profileNic); err != nil {
			err = fmt.Errorf("cannot deploy VM %s from profile: %w", vmName, err)
			setInfraFailure(rctx, capxmetrics.OpProfileNIC, createErrorFailureReason, err)
			return nil, err
		}
	}

	if len(subnetUUIDs) > len(profileNics) {
		err := fmt.Errorf("vmProfile has %d NICs but %d subnets provided; cannot map vmProfileNicExtId",
			len(profileNics), len(subnetUUIDs))
		log.Info(err.Error())
		setInfraFailure(rctx, capxmetrics.OpProfileNIC, createErrorFailureReason, err)
		return nil, err
	}

	dpOffloadCompatible, err := r.resolveDpOffloadCompatibility(rctx, profileNics, subnetUUIDs, effectiveProject)
	if err != nil {
		err = fmt.Errorf("failed to resolve DP-offload subnets for VM %s: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpProfileNIC, createErrorFailureReason, err)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpProfileNIC, err, false)
		}
		return nil, err
	}

	subnetByProfileNic, err := assignSubnetsToProfileNics(profileNics, subnetUUIDs, dpOffloadCompatible)
	if err != nil {
		err = fmt.Errorf("cannot deploy VM %s from profile: %w", vmName, err)
		setInfraFailure(rctx, capxmetrics.OpProfileNIC, createErrorFailureReason, err)
		return nil, err
	}
	if dpOffloadCompatible != nil {
		logUnattachedSubnets(log, rctx.NutanixMachine.Name, subnetUUIDs, subnetByProfileNic, dpOffloadCompatible)
	}

	nics := make([]vmmconfig.VmProfileDeployVmNic, 0, len(profileNics))
	for idx, profileNic := range profileNics {
		subnetUUID, hasSubnet := subnetByProfileNic[idx]
		if !hasSubnet {
			// More virtual-Ethernet NICs than machine subnets: leave the extra profile NICs out.
			continue
		}

		vmNic := vmmconfig.NewVmProfileDeployVmNic()
		vmNic.VmProfileNicExtId = profileNic.ExtId
		subnetRef := vmmconfig.NewSubnetReference()
		subnetRef.ExtId = ptr.To(subnetUUID)
		vmNic.Subnet = subnetRef
		nics = append(nics, *vmNic)
	}

	r.logProfileNicMapping(log, vmProfile, nics)
	return nics, nil
}

// resolveDpOffloadCompatibility returns, per subnet UUID, whether it can back a
// DP-offload NIC. It only queries Prism when the profile has DP-offload NICs.
func (r *NutanixMachineReconciler) resolveDpOffloadCompatibility(
	rctx *nctx.MachineContext,
	profileNics []vmmconfig.VmProfileNic,
	subnetUUIDs []string,
	effectiveProject *nctx.ProjectInfo,
) (map[string]services.SubnetDpOffloadInfo, error) {
	if !slices.ContainsFunc(profileNics, profileNicIsDpOffload) || len(subnetUUIDs) == 0 {
		return nil, nil
	}
	return services.GetSubnetsDpOffloadInfo(rctx.Context, rctx.ConvergedClient, subnetUUIDs, effectiveProject, rctx.PCVersion)
}

const (
	dpOffloadNicBackingObjectType       = "vmm.v4.ahv.config.VmProfileDpOffloadNicBackingInfo"
	virtualEthernetNicBackingObjectType = "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo"
)

// validateProfileNicBacking fails terminally when a VM profile NIC has no backing
// type or one other than virtual Ethernet or DP-offload, the only VM-profile NIC
// backings in the Prism schema, instead of deploying it without a subnet.
func validateProfileNicBacking(nic vmmconfig.VmProfileNic) error {
	if profileNicTakesSubnet(nic) {
		return nil
	}
	extID := ptr.Deref(nic.ExtId, "")
	backingType := profileNicBackingObjectType(nic)
	if backingType == "" {
		return services.NewTerminalError(fmt.Sprintf("vmProfile NIC %s has no backing type", extID))
	}
	return services.NewTerminalError(fmt.Sprintf(
		"vmProfile NIC %s has unsupported backing type %s; supported: %s",
		extID, backingType, strings.Join([]string{
			virtualEthernetNicBackingObjectType,
			dpOffloadNicBackingObjectType,
		}, ", "),
	))
}

// profileNicIsDpOffload reports whether the VM profile NIC is a DP-offload NIC,
// either as the typed SDK variant or by its Prism backing type string.
func profileNicIsDpOffload(nic vmmconfig.VmProfileNic) bool {
	return profileNicBackingObjectType(nic) == dpOffloadNicBackingObjectType
}

// profileNicBackingObjectType is the Prism backing type string for a VM-profile NIC.
// DP-offload is a typed SDK variant. Virtual Ethernet is not typed in this SDK
// version, so this uses the discriminator and, when GetBackingInfo returns the
// unknown-variant map, $objectType.
func profileNicBackingObjectType(nic vmmconfig.VmProfileNic) string {
	if _, ok := nic.GetBackingInfo().(vmmconfig.VmProfileDpOffloadNicBackingInfo); ok {
		return dpOffloadNicBackingObjectType
	}
	if d := ptr.Deref(nic.BackingInfoItemDiscriminator_, ""); d != "" {
		return d
	}
	backing, ok := nic.GetBackingInfo().(map[string]interface{})
	if !ok {
		return ""
	}
	objectType, _ := backing["$objectType"].(string)
	return objectType
}

// profileNicIsVirtualEthernet reports whether the VM profile NIC is a virtual
// Ethernet NIC (model VIRTIO or E1000). Both take an L2 subnet. A missing
// backing is not treated as virtual Ethernet: the VIRTIO default applies only
// when the model is omitted on a virtual-Ethernet backing, not when backingInfo
// is absent.
func profileNicIsVirtualEthernet(nic vmmconfig.VmProfileNic) bool {
	return profileNicBackingObjectType(nic) == virtualEthernetNicBackingObjectType
}

// profileNicTakesSubnet is the allowlist of VM-profile NIC kinds that get a
// subnet on deploy: DP-offload and virtual Ethernet.
func profileNicTakesSubnet(nic vmmconfig.VmProfileNic) bool {
	return profileNicIsDpOffload(nic) || profileNicIsVirtualEthernet(nic)
}

// assignSubnetsToProfileNics maps machine subnets onto VM profile NIC indexes by
// NIC class rather than list position:
//   - virtual-Ethernet NICs take the machine subnets in order; extra virtual-
//     Ethernet NICs get none and are left out of the deploy.
//   - DP-offload NICs always get a subnet, because Prism uses it as DP-offload
//     NIC network info. Each takes the next subnet not used by a virtual-
//     Ethernet NIC that is overlay or advanced VLAN, and otherwise reuses the
//     first such subnet. Basic VLAN subnets are never assigned to a DP-offload NIC.
func assignSubnetsToProfileNics(
	profileNics []vmmconfig.VmProfileNic,
	subnetUUIDs []string,
	dpOffloadInfo map[string]services.SubnetDpOffloadInfo,
) (map[int]string, error) {
	assigned := make(map[int]string, len(profileNics))
	used := make([]bool, len(subnetUUIDs))

	next := 0
	for idx, nic := range profileNics {
		if !profileNicIsVirtualEthernet(nic) || next >= len(subnetUUIDs) {
			continue
		}
		assigned[idx] = subnetUUIDs[next]
		used[next] = true
		next++
	}

	compatible := func(subnetUUID string) bool {
		return dpOffloadInfo[subnetUUID].Compatible
	}
	firstCompatible := slices.IndexFunc(subnetUUIDs, compatible)
	for idx, nic := range profileNics {
		if !profileNicIsDpOffload(nic) {
			continue
		}
		pick := -1
		for i, subnetUUID := range subnetUUIDs {
			if !used[i] && compatible(subnetUUID) {
				pick = i
				break
			}
		}
		if pick < 0 {
			pick = firstCompatible
		}
		if pick < 0 {
			return nil, services.NewTerminalError(dpOffloadNoSubnetMessage(*nic.ExtId, subnetUUIDs, dpOffloadInfo))
		}
		assigned[idx] = subnetUUIDs[pick]
		used[pick] = true
	}
	return assigned, nil
}

// logUnattachedSubnets reports machine subnets that no profile NIC received, which
// happens when a basic VLAN is skipped for a DP-offload NIC.
func logUnattachedSubnets(
	log logr.Logger,
	machineName string,
	subnetUUIDs []string,
	subnetByProfileNic map[int]string,
	dpOffloadInfo map[string]services.SubnetDpOffloadInfo,
) {
	attached := make(map[string]bool, len(subnetByProfileNic))
	for _, subnetUUID := range subnetByProfileNic {
		attached[subnetUUID] = true
	}
	for _, subnetUUID := range subnetUUIDs {
		if attached[subnetUUID] {
			continue
		}
		log.Info(fmt.Sprintf(
			"subnet %s is listed on NutanixMachine %s but not attached to any NIC: DP-offload NICs require Overlay or Advanced VLAN",
			cmp.Or(dpOffloadInfo[subnetUUID].Name, subnetUUID), machineName,
		))
	}
}

func dpOffloadNoSubnetMessage(nicExtID string, subnetUUIDs []string, dpOffloadInfo map[string]services.SubnetDpOffloadInfo) string {
	if len(subnetUUIDs) == 0 {
		return fmt.Sprintf("DP Offload NIC %s requires a subnet but the machine lists none (DP Offload NIC Network Info would be EMPTY)", nicExtID)
	}
	subnets := make([]string, len(subnetUUIDs))
	for i, subnetUUID := range subnetUUIDs {
		info := dpOffloadInfo[subnetUUID]
		subnets[i] = fmt.Sprintf("%s (%s)", cmp.Or(info.Name, subnetUUID), cmp.Or(info.Type, "unknown type"))
	}
	return fmt.Sprintf(
		"DP Offload NIC %s requires an Overlay or Advanced VLAN subnet; none of the machine subnets are Overlay or Advanced VLAN: %s",
		nicExtID, strings.Join(subnets, ", "),
	)
}

func (r *NutanixMachineReconciler) logProfileNicMapping(
	log logr.Logger,
	vmProfile *vmmconfig.VmProfile,
	nics []vmmconfig.VmProfileDeployVmNic,
) {
	profileNicExtIDs := make([]string, len(vmProfile.VmConfiguration.Nics))
	for i, nic := range vmProfile.VmConfiguration.Nics {
		if nic.ExtId != nil {
			profileNicExtIDs[i] = *nic.ExtId
		}
	}
	deployNicInfo := make([]string, len(nics))
	for i, nic := range nics {
		subnetID := ""
		if nic.Subnet != nil && nic.Subnet.ExtId != nil {
			subnetID = *nic.Subnet.ExtId
		}
		extID := ""
		if nic.VmProfileNicExtId != nil {
			extID = *nic.VmProfileNicExtId
		}
		deployNicInfo[i] = fmt.Sprintf("nic[%d]: subnet=%s, profileNicExtId=%s", i, subnetID, extID)
	}
	log.Info(fmt.Sprintf("VM profile NIC extIds: %v; deploy NIC mapping: %v", profileNicExtIDs, deployNicInfo))
}

// addGuestCustomizationToDeployParams adds guest customization to DeployVmFromVmProfileParams
func (r *NutanixMachineReconciler) addGuestCustomizationToDeployParams(rctx *nctx.MachineContext, params *vmmconfig.DeployVmFromVmProfileParams) error {
	// Get the bootstrapData
	bootstrapRef := rctx.NutanixMachine.Spec.BootstrapRef
	if bootstrapRef == nil {
		return errors.New("NutanixMachine spec.BootstrapRef is nil.")
	}
	if bootstrapRef.Kind == infrav1.NutanixMachineBootstrapRefKindSecret {
		bootstrapData, err := r.getBootstrapData(rctx)
		if err != nil {
			return err
		}

		// TODO: Remove this once AOS 7.3 is no longer supported
		// Remove the jinja template line to fix AOS 7.3 regression where VMM service
		// incorrectly checks for #cloud-config being the prefix. The bootstrap data typically
		// starts with "## template: jinja\n#cloud-config\n" but AOS 7.3 expects #cloud-config first.
		bootstrapData = bytes.TrimPrefix(bootstrapData, []byte("## template: jinja\n"))
		// TODO: Remove this once AOS 7.3 is no longer supported
		// substitute {{ ds.meta_data.hostname }} with the machine name
		// to fix AOS 7.3 regression where VMM service
		// incorrectly checks for #cloud-config being the prefix. The bootstrap data typically
		// starts with "## template: jinja\n#cloud-config\n" but AOS 7.3 expects #cloud-config first.
		bootstrapData = bytes.ReplaceAll(bootstrapData, []byte("{{ ds.meta_data.hostname }}"), []byte(rctx.Machine.Name))
		// Encode the bootstrapData by base64
		bsdataEncoded := base64.StdEncoding.EncodeToString(bootstrapData)
		metadata := fmt.Sprintf("{\"hostname\": \"%s\", \"uuid\": \"%s\"}", rctx.Machine.Name, uuid.New())
		metadataEncoded := base64.StdEncoding.EncodeToString([]byte(metadata))

		cloudInit := vmmconfig.NewCloudInit()
		cloudInit.Metadata = ptr.To(metadataEncoded)
		cloudInit.DatasourceType = vmmconfig.CLOUDINITDATASOURCETYPE_CONFIG_DRIVE_V2.Ref()
		userData := vmmconfig.NewUserdata()
		userData.Value = ptr.To(bsdataEncoded)
		err = cloudInit.SetCloudInitScript(*userData)
		if err != nil {
			return err
		}
		cloudInit.CloudInitScriptItemDiscriminator_ = nil

		// Use VmProfileDeployVmGuestCustomizationParams for deploy params
		guestCustomization := vmmconfig.NewVmProfileDeployVmGuestCustomizationParams()
		err = guestCustomization.SetConfig(*cloudInit)
		if err != nil {
			return err
		}
		params.GuestCustomization = guestCustomization
	}
	return nil
}

// powerOnVM powers on the VM, waits for the task to complete, and returns the
// re-fetched VM. Both the "existing VM found off" and "newly created VM" paths
// use this so power-on error handling stays in one place.
func (r *NutanixMachineReconciler) powerOnVM(rctx *nctx.MachineContext, vmUUID, vmName string, effectiveProject *nctx.ProjectInfo) (*vmmconfig.Vm, error) {
	ctx := rctx.Context
	log := ctrl.LoggerFrom(ctx)
	convergedClient := rctx.ConvergedClient

	var effectiveProjectExtID *string
	if effectiveProject != nil {
		effectiveProjectExtID = effectiveProject.ExtID
	}

	// AHV assigns GPUs at power-on, so a GPU taken after GetGPUList shows up here.
	if err := errIfGPUWaitBackoffActive(rctx); err != nil {
		return nil, err
	}
	if err := errIfPowerOnCapacityBackoffActive(rctx); err != nil {
		return nil, err
	}

	log.Info(fmt.Sprintf("Powering on VM %s", vmName))
	powerOnTask, err := convergedClient.VMs.PowerOnVM(ctx, vmUUID)
	if err != nil {
		return nil, r.powerOnFailure(rctx, fmt.Errorf("error occured while powering on VM %s: %w", vmName, err), err)
	}
	// The power-on wait does not return the task struct, so the duration is wall clock.
	// Canceled versus failed is Operation.Status, not the error text.
	waitStarted := time.Now()
	_, err = waitForConvergedOperation(ctx, convergedClient, powerOnTask)
	waited := time.Since(waitStarted)
	if err != nil {
		if powerOnTask != nil {
			observePowerOnTaskFailure(powerOnTask.Status(), waited, err)
		}
		return nil, r.powerOnFailure(rctx, fmt.Errorf("error occured while waiting for VM %s to power on: %w", vmName, err), err)
	}
	if clearErr := r.clearGPUWaitAnnotations(rctx); clearErr != nil {
		log.Error(clearErr, "failed to clear GPU wait annotations after VM power on")
	}
	if clearErr := r.clearPowerOnCapacityAnnotations(rctx); clearErr != nil {
		log.Error(clearErr, "failed to clear power-on capacity annotations after VM power on")
	}
	capxmetrics.Default().ObservePrismTask(capxmetrics.ResourceNutanixMachine, capxmetrics.OpPowerOn, capxmetrics.StateSucceeded, waited, true)
	recordInfraSuccess(capxmetrics.OpPowerOn)

	log.Info(fmt.Sprintf("Fetching VM %s after power on", vmName))
	vm, err := FindVMByUUID(ctx, convergedClient, vmUUID, effectiveProjectExtID, rctx.PCVersion)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while getting VM %s after power on: %w", vmName, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpVMLookup, powerOnErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpVMLookup, errorMsg, false)
		}
		return nil, errorMsg
	}
	return vm, nil
}

// isGPUShortage reports whether err is a GPU shortage for this machine. VMM-31304
// covers any PCIe device, so it only counts for machines that request GPUs.
func isGPUShortage(rctx *nctx.MachineContext, err error) bool {
	return len(rctx.NutanixMachine.Spec.GPUs) > 0 && services.IsGPUInsufficientResources(err)
}

// powerOnFailure turns a GPU shortage into the #826 GPU wait, a capacity /
// scheduling shortage into the power-on capacity budget, and otherwise sets
// PowerOnError for non-retryable errors. Other retriable errors (etag, timeout)
// stay uncapped.
func (r *NutanixMachineReconciler) powerOnFailure(rctx *nctx.MachineContext, errMsg, err error) error {
	if isGPUShortage(rctx, err) {
		return r.recoverNoAvailableGPUs(rctx, fmt.Errorf("%w: %w", services.ErrNoAvailableGPUs, errMsg), powerOnErrorFailureReason, false)
	}
	if !isRetryableAPIError(err) {
		setInfraFailure(rctx, capxmetrics.OpPowerOn, powerOnErrorFailureReason, errMsg)
		return errMsg
	}
	if services.IsCapacityShortage(err) {
		return r.recoverPowerOnCapacityShortage(rctx, errMsg)
	}
	noteInfraAttempt(rctx, capxmetrics.OpPowerOn, errMsg, false)
	return errMsg
}

// recoverPowerOnCapacityShortage arms a durable power-on backoff after a confirmed
// Prism capacity/scheduling shortage. The fourth observation sets PowerOnError
// and does not schedule another wait. Separate from the GPU wait and create budgets.
func (r *NutanixMachineReconciler) recoverPowerOnCapacityShortage(rctx *nctx.MachineContext, powerOnErr error) error {
	log := ctrl.LoggerFrom(rctx.Context)
	failureCount := powerOnCapacityFailureCount(rctx.NutanixMachine) + 1

	if failureCount >= maxPowerOnCapacityAttempts {
		if persistErr := r.persistPowerOnCapacityBackoff(rctx, nil, failureCount); persistErr != nil {
			return fmt.Errorf("failed to persist power-on capacity failure count: %w (power-on error: %v)", persistErr, powerOnErr)
		}
		terminalErr := fmt.Errorf("prism VM power on failed due to capacity shortage %d times; not retrying: %w", failureCount, powerOnErr)
		setPowerOnCapacityShortageCondition(rctx, failureCount, 0, powerOnErr)
		setInfraFailure(rctx, capxmetrics.OpPowerOn, powerOnErrorFailureReason, terminalErr)
		log.Info("Power-on capacity retries exhausted; set failureReason",
			"attempts", failureCount,
			"failureReason", powerOnErrorFailureReason)
		return terminalErr
	}

	retryAt := nowFunc().Add(powerOnCapacityRetryAfter)
	if persistErr := r.persistPowerOnCapacityBackoff(rctx, &retryAt, failureCount); persistErr != nil {
		return fmt.Errorf("failed to persist power-on capacity backoff: %w (power-on error: %v)", persistErr, powerOnErr)
	}
	setPowerOnCapacityShortageCondition(rctx, failureCount, powerOnCapacityRetryAfter, powerOnErr)
	log.Info("Armed power-on capacity backoff after Prism shortage; will retry",
		"attempt", failureCount,
		"maxAttempts", maxPowerOnCapacityAttempts,
		"retryAfter", powerOnCapacityRetryAfter.String(),
		"retryAt", retryAt.UTC().Format(time.RFC3339))
	noteInfraAttempt(rctx, capxmetrics.OpPowerOn, powerOnErr, false)
	return &delayedReconcileError{
		after: powerOnCapacityRetryAfter,
		err:   fmt.Errorf("prism capacity shortage (attempt %d/%d); retrying power on after %s: %w", failureCount, maxPowerOnCapacityAttempts, powerOnCapacityRetryAfter, powerOnErr),
	}
}

func setPowerOnCapacityShortageCondition(rctx *nctx.MachineContext, attempt int, retryAfter time.Duration, powerOnErr error) {
	var msg string
	if attempt >= maxPowerOnCapacityAttempts {
		msg = fmt.Sprintf("VM power on failed due to Prism capacity shortage after %d attempts; not retrying: %v", attempt, powerOnErr)
	} else {
		msg = fmt.Sprintf("VM power on failed due to Prism capacity shortage (attempt %d/%d); will retry after %s: %v", attempt, maxPowerOnCapacityAttempts, retryAfter, powerOnErr)
	}
	v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.PowerOnCapacityShortage, capiv1beta1.ConditionSeverityWarning, "%s", msg)
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:    string(infrav1.VMProvisionedCondition),
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.PowerOnCapacityShortage,
		Message: msg,
	})
}

// persistPowerOnCapacityBackoff records a power-on capacity/scheduling shortage.
// retryAt nil means retries are exhausted (clear retry-after, keep the count).
func (r *NutanixMachineReconciler) persistPowerOnCapacityBackoff(rctx *nctx.MachineContext, retryAt *time.Time, failureCount int) error {
	apply := func(machine *infrav1.NutanixMachine) {
		if machine.Annotations == nil {
			machine.Annotations = map[string]string{}
		}
		machine.Annotations[VMPowerOnCapacityFailureCountAnnotation] = strconv.Itoa(failureCount)
		if retryAt != nil {
			machine.Annotations[VMPowerOnCapacityRetryAfterAnnotation] = retryAt.UTC().Format(time.RFC3339)
		} else {
			delete(machine.Annotations, VMPowerOnCapacityRetryAfterAnnotation)
		}
	}

	patched := rctx.NutanixMachine.DeepCopy()
	apply(patched)
	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return err
	}
	apply(rctx.NutanixMachine)
	return nil
}

// clearPowerOnCapacityAnnotations removes power-on capacity backoff/count after
// the VM powers on successfully.
func (r *NutanixMachineReconciler) clearPowerOnCapacityAnnotations(rctx *nctx.MachineContext) error {
	if rctx.NutanixMachine.Annotations[VMPowerOnCapacityRetryAfterAnnotation] == "" &&
		rctx.NutanixMachine.Annotations[VMPowerOnCapacityFailureCountAnnotation] == "" {
		return nil
	}

	patched := rctx.NutanixMachine.DeepCopy()
	delete(patched.Annotations, VMPowerOnCapacityRetryAfterAnnotation)
	delete(patched.Annotations, VMPowerOnCapacityFailureCountAnnotation)
	if err := r.Patch(rctx.Context, patched, client.MergeFrom(rctx.NutanixMachine)); err != nil {
		return err
	}
	delete(rctx.NutanixMachine.Annotations, VMPowerOnCapacityRetryAfterAnnotation)
	delete(rctx.NutanixMachine.Annotations, VMPowerOnCapacityFailureCountAnnotation)
	return nil
}

// errIfPowerOnCapacityBackoffActive returns a delayed reconcile error when a
// previous power-on capacity shortage is still within its backoff window.
func errIfPowerOnCapacityBackoffActive(rctx *nctx.MachineContext) error {
	remaining, ok := remainingPowerOnCapacityBackoff(rctx.NutanixMachine, nowFunc())
	if !ok {
		return nil
	}
	log := ctrl.LoggerFrom(rctx.Context)
	log.Info("Power-on capacity backoff in effect; skipping Prism PowerOn",
		"remaining", remaining.String(),
		"retryAt", rctx.NutanixMachine.Annotations[VMPowerOnCapacityRetryAfterAnnotation])
	return &delayedReconcileError{
		after: remaining,
		err:   fmt.Errorf("waiting %s before retrying VM power on after previous capacity shortage", remaining.Round(time.Second)),
	}
}

func (r *NutanixMachineReconciler) addGuestCustomizationToVM(rctx *nctx.MachineContext, vm *vmmconfig.Vm) error {
	// Get the bootstrapData
	bootstrapRef := rctx.NutanixMachine.Spec.BootstrapRef
	if bootstrapRef == nil {
		return errors.New("NutanixMachine spec.BootstrapRef is nil.")
	}
	if bootstrapRef.Kind == infrav1.NutanixMachineBootstrapRefKindSecret {
		bootstrapData, err := r.getBootstrapData(rctx)
		if err != nil {
			return err
		}

		// TODO: Remove this once AOS 7.3 is no longer supported
		// Remove the jinja template line to fix AOS 7.3 regression where VMM service
		// incorrectly checks for #cloud-config being the prefix. The bootstrap data typically
		// starts with "## template: jinja\n#cloud-config\n" but AOS 7.3 expects #cloud-config first.
		bootstrapData = bytes.TrimPrefix(bootstrapData, []byte("## template: jinja\n"))
		// TODO: Remove this once AOS 7.3 is no longer supported
		// substitute {{ ds.meta_data.hostname }} with the machine name
		// to fix AOS 7.3 regression where VMM service
		// incorrectly checks for #cloud-config being the prefix. The bootstrap data typically
		// starts with "## template: jinja\n#cloud-config\n" but AOS 7.3 expects #cloud-config first.
		bootstrapData = bytes.ReplaceAll(bootstrapData, []byte("{{ ds.meta_data.hostname }}"), []byte(rctx.Machine.Name))
		// Encode the bootstrapData by base64
		bsdataEncoded := base64.StdEncoding.EncodeToString(bootstrapData)
		metadata := fmt.Sprintf("{\"hostname\": \"%s\", \"uuid\": \"%s\"}", rctx.Machine.Name, uuid.New())
		metadataEncoded := base64.StdEncoding.EncodeToString([]byte(metadata))

		cloudInit := vmmconfig.NewCloudInit()
		cloudInit.Metadata = ptr.To(metadataEncoded)
		cloudInit.DatasourceType = vmmconfig.CLOUDINITDATASOURCETYPE_CONFIG_DRIVE_V2.Ref()
		userData := vmmconfig.NewUserdata()
		userData.Value = ptr.To(bsdataEncoded)
		err = cloudInit.SetCloudInitScript(*userData)
		if err != nil {
			return err
		}
		cloudInit.CloudInitScriptItemDiscriminator_ = nil

		vm.GuestCustomization = vmmconfig.NewGuestCustomizationParams()
		err = vm.GuestCustomization.SetConfig(*cloudInit)
		if err != nil {
			return err
		}
	}

	return nil
}

func getVmProfileDeployDisks(rctx *nctx.MachineContext, effectiveProject *nctx.ProjectInfo) ([]vmmconfig.VmProfileDeployVmDisk, error) {
	// Build a VmProfileDeployVmDisk that references the OS image via the VMProfile-specific backing info type.
	var nodeOSImage *imageModels.Image
	var err error
	if rctx.NutanixMachine.Spec.Image != nil {
		nodeOSImage, err = services.GetImage(
			rctx.Context,
			rctx.ConvergedClient,
			*rctx.NutanixMachine.Spec.Image,
			effectiveProject,
			rctx.PCVersion,
		)
	} else if rctx.NutanixMachine.Spec.ImageLookup != nil {
		nodeOSImage, err = services.GetImageByLookup(
			rctx.Context,
			rctx.ConvergedClient,
			rctx.NutanixMachine.Spec.ImageLookup.Format,
			&rctx.NutanixMachine.Spec.ImageLookup.BaseOS,
			&rctx.Machine.Spec.Version,
			effectiveProject,
			rctx.PCVersion,
		)
	} else {
		err := services.NewTerminalError("image must be specified for VM profile deploy")
		setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, err)
		return nil, err
	}
	if err != nil {
		errorMsg := fmt.Errorf("failed to get system disk image %q: %w", rctx.NutanixMachine.Spec.Image, err)
		noteImageLookup(rctx, errorMsg)
		return nil, errorMsg
	}
	markedForDeletion, err := services.ImageMarkedForDeletion(rctx.Context, rctx.ConvergedClient, nodeOSImage)
	if err != nil {
		noteImageLookup(rctx, err)
		return nil, err
	}
	if markedForDeletion {
		err := fmt.Errorf("system disk image %s is being deleted", *nodeOSImage.ExtId)
		setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, err)
		return nil, err
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpImage)

	systemDiskSizeInBytes := rctx.NutanixMachine.Spec.SystemDiskSize.Value()

	backing := *vmmconfig.NewVmProfileDeployVmDiskBackingInfo()
	backing.DiskSizeBytes = ptr.To(systemDiskSizeInBytes)

	ds := vmmconfig.NewVmProfileDeployVmDiskDataSource()
	imgRef := *vmmconfig.NewVmProfileDeployVmDiskImageDataSourceReference()
	imgRef.ImageExtId = nodeOSImage.ExtId
	if err := ds.SetReference(imgRef); err != nil {
		setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, err)
		return nil, err
	}
	// Clear discriminator fields to avoid schema validation errors
	ds.ReferenceItemDiscriminator_ = nil
	backing.DataSource = ds

	deployDisk := vmmconfig.NewVmProfileDeployVmDisk()
	if err := deployDisk.SetBackingInfo(backing); err != nil {
		setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, err)
		return nil, err
	}
	deployDisk.BackingInfoItemDiscriminator_ = nil

	return []vmmconfig.VmProfileDeployVmDisk{*deployDisk}, nil
}

// noteImageLookup records one image lookup failure.
// A retryable API error stays retryable. Anything else sets FailureReason.
func noteImageLookup(rctx *nctx.MachineContext, err error) {
	if err == nil {
		return
	}
	if isRetryableAPIError(err) {
		noteInfraAttempt(rctx, capxmetrics.OpImage, err, false)
		return
	}
	setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, err)
}

func getDiskList(rctx *nctx.MachineContext, peUUID string, effectiveProject *nctx.ProjectInfo, resourceGroup *multidomainModels.ResourceGroup) ([]vmmconfig.Disk, []vmmconfig.CdRom, error) {
	disks := make([]vmmconfig.Disk, 0)
	cdRoms := make([]vmmconfig.CdRom, 0)

	systemDisk, err := getSystemDisk(rctx, effectiveProject)
	if err != nil {
		return nil, nil, err
	}
	disks = append(disks, *systemDisk)

	bootstrapRef := rctx.NutanixMachine.Spec.BootstrapRef
	if bootstrapRef != nil && bootstrapRef.Kind == infrav1.NutanixMachineBootstrapRefKindImage {
		bootstrapDisk, err := getBootstrapDisk(rctx, effectiveProject)
		if err != nil {
			return nil, nil, err
		}

		cdRoms = append(cdRoms, *bootstrapDisk)
	}

	dataDisks, dataCdRoms, err := getDataDisks(rctx, peUUID, effectiveProject, resourceGroup)
	if err != nil {
		return nil, nil, err
	}
	disks = append(disks, dataDisks...)
	cdRoms = append(cdRoms, dataCdRoms...)

	return disks, cdRoms, nil
}

func getSystemDisk(rctx *nctx.MachineContext, effectiveProject *nctx.ProjectInfo) (*vmmconfig.Disk, error) {
	var nodeOSImage *imageModels.Image
	var err error
	if rctx.NutanixMachine.Spec.Image != nil {
		nodeOSImage, err = services.GetImage(
			rctx.Context,
			rctx.ConvergedClient,
			*rctx.NutanixMachine.Spec.Image,
			effectiveProject,
			rctx.PCVersion,
		)
	} else if rctx.NutanixMachine.Spec.ImageLookup != nil {
		nodeOSImage, err = services.GetImageByLookup(
			rctx.Context,
			rctx.ConvergedClient,
			rctx.NutanixMachine.Spec.ImageLookup.Format,
			&rctx.NutanixMachine.Spec.ImageLookup.BaseOS,
			&rctx.Machine.Spec.Version,
			effectiveProject,
			rctx.PCVersion,
		)
	}
	if err != nil {
		errorMsg := fmt.Errorf("failed to get system disk image %q: %w", rctx.NutanixMachine.Spec.Image, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpImage, errorMsg, false)
		}
		return nil, errorMsg
	}
	// Consider this a precaution. If the image is marked for deletion after we
	// create the "VM create" task, then that task will fail. We will handle that
	// failure separately.
	markedForDeletion, err := services.ImageMarkedForDeletion(rctx.Context, rctx.ConvergedClient, nodeOSImage)
	if err != nil {
		noteImageLookup(rctx, err)
		return nil, err
	}
	if markedForDeletion {
		err := fmt.Errorf("system disk image %s is being deleted", *nodeOSImage.ExtId)
		setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, err)
		return nil, err
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpImage)

	systemDiskSizeInBytes := rctx.NutanixMachine.Spec.SystemDiskSize.Value()
	systemDisk, err := services.CreateSystemDiskSpec(*nodeOSImage.ExtId, systemDiskSizeInBytes)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while creating system disk spec: %w", err)
		setInfraFailure(rctx, capxmetrics.OpDisk, createErrorFailureReason, errorMsg)
		return nil, errorMsg
	}

	return systemDisk, nil
}

func getBootstrapDisk(rctx *nctx.MachineContext, effectiveProject *nctx.ProjectInfo) (*vmmconfig.CdRom, error) {
	bootstrapImageRef := infrav1.NutanixResourceIdentifier{
		Type: infrav1.NutanixIdentifierName,
		Name: ptr.To(rctx.NutanixMachine.Spec.BootstrapRef.Name),
	}
	bootstrapImage, err := services.GetImage(rctx.Context, rctx.ConvergedClient, bootstrapImageRef, effectiveProject, rctx.PCVersion)
	if err != nil {
		errorMsg := fmt.Errorf("failed to get bootstrap disk image %q: %w", bootstrapImageRef, err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpImage, errorMsg, false)
		}
		return nil, errorMsg
	}
	// Consider this a precaution. If the image is marked for deletion after we
	// create the "VM create" task, then that task will fail. We will handle that
	// failure separately.
	markedForDeletion, err := services.ImageMarkedForDeletion(rctx.Context, rctx.ConvergedClient, bootstrapImage)
	if err != nil {
		noteImageLookup(rctx, err)
		return nil, err
	}
	if markedForDeletion {
		err := fmt.Errorf("bootstrap disk image %s is being deleted", *bootstrapImage.ExtId)
		setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, err)
		return nil, err
	}
	recordCreateStepSuccess(rctx, capxmetrics.OpImage)

	cdRom := vmmconfig.NewCdRom()
	cdRom.DiskAddress = vmmconfig.NewCdRomAddress()
	cdRom.DiskAddress.Index = ptr.To(0)
	cdRom.DiskAddress.BusType = vmmconfig.CDROMBUSTYPE_IDE.Ref()
	cdRom.BackingInfo = services.NewVMDiskWithImageRef(bootstrapImage.ExtId, 0)

	return cdRom, nil
}

func getDataDisks(rctx *nctx.MachineContext, peUUID string, effectiveProject *nctx.ProjectInfo, resourceGroup *multidomainModels.ResourceGroup) ([]vmmconfig.Disk, []vmmconfig.CdRom, error) {
	dataDisks, dataCdRoms, err := services.CreateDataDiskList(rctx.Context, rctx.ConvergedClient, rctx.NutanixMachine.Spec.DataDisks, peUUID, effectiveProject, rctx.PCVersion, resourceGroup)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while creating data disk spec: %w", err)
		if !isRetryableAPIError(err) {
			setInfraFailure(rctx, capxmetrics.OpDisk, createErrorFailureReason, errorMsg)
		} else {
			noteInfraAttempt(rctx, capxmetrics.OpDisk, errorMsg, false)
		}
		return nil, nil, errorMsg
	}

	return dataDisks, dataCdRoms, nil
}

// getBootstrapData returns the Bootstrap data from the ref secret
func (r *NutanixMachineReconciler) getBootstrapData(rctx *nctx.MachineContext) ([]byte, error) {
	if rctx.NutanixMachine.Spec.BootstrapRef == nil {
		return nil, errors.New("NutanixMachine spec.BootstrapRef is nil.")
	}

	secretName := rctx.NutanixMachine.Spec.BootstrapRef.Name
	secret := &corev1.Secret{}
	secretKey := apitypes.NamespacedName{
		Namespace: rctx.NutanixMachine.Spec.BootstrapRef.Namespace,
		Name:      secretName,
	}
	if err := r.Get(rctx.Context, secretKey, secret); err != nil {
		return nil, errors.Wrapf(err, "failed to retrieve bootstrap data secret %s", secretName)
	}

	value, ok := secret.Data["value"]
	if !ok {
		return nil, errors.New("error retrieving bootstrap data: secret value key is missing")
	}

	return value, nil
}

// patchMachine persists rctx.NutanixMachine's current state, diffing it against before - a
// snapshot the caller must take with DeepCopy() *before* mutating the object. v1beta1patch.Helper
// computes its diff from whatever object it was constructed with, so building the helper from the
// already-mutated object (as opposed to a pre-mutation snapshot) makes the diff empty and the
// resulting patch a silent no-op.
func (r *NutanixMachineReconciler) patchMachine(rctx *nctx.MachineContext, before *infrav1.NutanixMachine) error {
	log := ctrl.LoggerFrom(rctx.Context)
	patchHelper, err := v1beta1patch.NewHelper(before, r.Client)
	if err != nil {
		errorMsg := fmt.Errorf("failed to create patch helper to patch machine %s: %w", rctx.NutanixMachine.Name, err)
		return errorMsg
	}
	err = patchHelper.Patch(rctx.Context, rctx.NutanixMachine)
	if err != nil {
		errorMsg := fmt.Errorf("failed to patch machine %s: %w", rctx.NutanixMachine.Name, err)
		return errorMsg
	}
	log.V(1).Info(fmt.Sprintf("Patched machine %s: Status %+v Spec %+v", rctx.NutanixMachine.Name, rctx.NutanixMachine.Status, rctx.NutanixMachine.Spec))
	return nil
}

// patchMachineCopy persists mutations on patched without writing rctx.NutanixMachine through the
// client. The client overwrites the object it patches with the server response, which would drop
// in-memory-only fields (finalizer, bootstrapRef) that the deferred reconcile patch still needs.
// Callers must copy durable fields they care about back onto rctx.NutanixMachine after this returns.
func (r *NutanixMachineReconciler) patchMachineCopy(rctx *nctx.MachineContext, patched *infrav1.NutanixMachine) error {
	log := ctrl.LoggerFrom(rctx.Context)
	patchHelper, err := v1beta1patch.NewHelper(rctx.NutanixMachine, r.Client)
	if err != nil {
		return fmt.Errorf("failed to create patch helper to patch machine %s: %w", patched.Name, err)
	}
	if err := patchHelper.Patch(rctx.Context, patched); err != nil {
		return fmt.Errorf("failed to patch machine %s: %w", patched.Name, err)
	}
	log.V(1).Info(fmt.Sprintf("Patched machine %s: Status %+v Spec %+v", patched.Name, patched.Status, patched.Spec))
	return nil
}

func getIpsFromIpv4Info(config *vmmconfig.Ipv4Info) []capiv1beta1.MachineAddress {
	addresses := []capiv1beta1.MachineAddress{}
	if config == nil {
		return addresses
	}

	for _, ip := range config.LearnedIpAddresses {
		if ip.Value == nil {
			continue
		}

		addresses = append(addresses, capiv1beta1.MachineAddress{
			Type:    capiv1beta1.MachineInternalIP,
			Address: *ip.Value,
		})
	}

	return addresses
}

// getAddressesFromNic extracts IP addresses from a NIC, preferring the new
// NicNetworkInfo over the deprecated NetworkInfo. SR-IOV NICs lack IP fields
// and fall back to the deprecated NetworkInfo.
func getAddressesFromNic(nic vmmconfig.Nic) []capiv1beta1.MachineAddress {
	var ipv4Config *vmmconfig.Ipv4Config
	var ipv4Info *vmmconfig.Ipv4Info

	if nicInfo := nic.GetNicNetworkInfo(); nicInfo != nil {
		switch info := nicInfo.(type) {
		case vmmconfig.VirtualEthernetNicNetworkInfo:
			ipv4Config = info.Ipv4Config
			ipv4Info = info.Ipv4Info
		case vmmconfig.DpOffloadNicNetworkInfo:
			ipv4Config = info.Ipv4Config
			ipv4Info = info.Ipv4Info
		case vmmconfig.SriovNicNetworkInfo:
			// SR-IOV NICs only carry VlanId; fall through to deprecated NetworkInfo.
			if nic.NetworkInfo != nil {
				ipv4Config = nic.NetworkInfo.Ipv4Config
				ipv4Info = nic.NetworkInfo.Ipv4Info
			}
		}
	} else if nic.NetworkInfo != nil {
		ipv4Config = nic.NetworkInfo.Ipv4Config
		ipv4Info = nic.NetworkInfo.Ipv4Info
	}

	if ipv4Config != nil && ipv4Config.IpAddress != nil && ipv4Config.IpAddress.Value != nil {
		return []capiv1beta1.MachineAddress{{
			Type:    capiv1beta1.MachineInternalIP,
			Address: *ipv4Config.IpAddress.Value,
		}}
	}

	return getIpsFromIpv4Info(ipv4Info)
}

func (r *NutanixMachineReconciler) assignAddressesToMachine(rctx *nctx.MachineContext, vm *vmmconfig.Vm) error {
	var addresses []capiv1beta1.MachineAddress
	for _, nic := range vm.Nics {
		addresses = append(addresses, getAddressesFromNic(nic)...)
	}

	machineName := ""
	if rctx.Machine != nil {
		machineName = rctx.Machine.Name
	}
	vmName := ptr.Deref(vm.Name, machineName)

	if len(addresses) == 0 {
		return fmt.Errorf("unable to determine network interfaces from VM: %s. Retrying: %w", vmName, errAddressesPending)
	}

	if vm.Name == nil {
		return fmt.Errorf("unable to determine hostname from VM %s: nil Name. Retrying: %w", machineName, errAddressesPending)
	}

	addresses = append(addresses, capiv1beta1.MachineAddress{
		Type:    capiv1beta1.MachineHostName,
		Address: *vm.Name,
	}, capiv1beta1.MachineAddress{
		Type:    capiv1beta1.MachineInternalDNS,
		Address: *vm.Name,
	})

	rctx.IP = addresses[0].Address
	rctx.NutanixMachine.Status.Addresses = addresses
	return nil
}

func (r *NutanixMachineReconciler) getMachineCategoryIdentifiers(rctx *nctx.MachineContext) ([]*infrav1.NutanixCategoryIdentifier, error) {
	log := ctrl.LoggerFrom(rctx.Context)
	categoryIdentifiers := GetDefaultCAPICategoryIdentifiers(rctx.Cluster.Name)

	additionalCategories := rctx.NutanixMachine.Spec.AdditionalCategories
	if len(additionalCategories) > 0 {
		for _, at := range additionalCategories {
			additionalCat := at
			categoryIdentifiers = append(categoryIdentifiers, &additionalCat)
		}
	}

	// Add the vHADomain category if the machine is configured with a NutanixMetro/NutanixMetroSite
	// failureDomain. The vHADomain category is applied only at VM creation and is never re-synced onto
	// an already-created VM, so this must succeed before the VM is created. Returning the error (rather
	// than swallowing it) requeues the reconcile until the vHADomain and its Prism Central category are
	// ready; otherwise a VM created before the vHADomain is ready (e.g. the first control-plane node on
	// a fresh metro cluster) would be permanently left out of its metro protection policy/recovery plan.
	if isNutanixMetroFailureDomain(rctx.Machine.Spec.FailureDomain) ||
		isNutanixMetroSiteFailureDomain(rctx.Machine.Spec.FailureDomain) {
		vhaCategory, err := getVHADomainCategory(rctx, r.Client)
		if err != nil {
			return nil, err
		}
		categoryIdentifiers = append(categoryIdentifiers, vhaCategory)
		log.Info(fmt.Sprintf("Adding the vHADomain category (key: %s, value %s) to VM", vhaCategory.Key, vhaCategory.Value))
	}

	return categoryIdentifiers, nil
}

func (r *NutanixMachineReconciler) addBootTypeToVM(rctx *nctx.MachineContext, vm *vmmconfig.Vm) error {
	bootType := rctx.NutanixMachine.Spec.BootType
	// Defaults to legacy if boot type is not set.
	if bootType != "" {
		if bootType != infrav1.NutanixBootTypeLegacy && bootType != infrav1.NutanixBootTypeUEFI {
			errorMsg := fmt.Errorf("boot type must be %s or %s but was %s", string(infrav1.NutanixBootTypeLegacy), string(infrav1.NutanixBootTypeUEFI), bootType)
			v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.VMProvisionedCondition, infrav1.VMBootTypeInvalid, capiv1beta1.ConditionSeverityError, "%s", errorMsg.Error())
			v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
				Type:    string(infrav1.VMProvisionedCondition),
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.VMBootTypeInvalid,
				Message: errorMsg.Error(),
			})
			return errorMsg
		}

		bootOrder := []vmmconfig.BootDeviceType{vmmconfig.BOOTDEVICETYPE_CDROM, vmmconfig.BOOTDEVICETYPE_DISK, vmmconfig.BOOTDEVICETYPE_NETWORK}

		// Only modify VM spec if boot type is UEFI. Otherwise, assume default Legacy mode
		vm.BootConfig = vmmconfig.NewOneOfVmBootConfig()
		if bootType == infrav1.NutanixBootTypeUEFI {
			uefi := vmmconfig.NewUefiBoot()
			uefi.BootOrder = bootOrder
			err := vm.BootConfig.SetValue(*uefi)
			if err != nil {
				return err
			}
		} else {
			legacy := vmmconfig.NewLegacyBoot()
			legacy.BootOrder = bootOrder
			err := vm.BootConfig.SetValue(*legacy)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

type GetProjectFunc func(rctx *nctx.MachineContext, projectRef *infrav1.NutanixResourceIdentifier) (*nctx.ProjectInfo, error)

func (r *NutanixMachineReconciler) resolveEffectiveProject(rctx *nctx.MachineContext) (*nctx.ProjectInfo, error) {
	log := ctrl.LoggerFrom(rctx.Context)
	vmName := ""
	if rctx.Machine != nil {
		vmName = rctx.Machine.Name
	}

	projectRef := rctx.NutanixMachine.Spec.Project

	if projectRef != nil {
		// PC < 7.6 doesn't expose the v4 projects API, so resolve the
		// explicitly-requested project via the v3 client instead.
		var project *nctx.ProjectInfo
		var err error
		if services.IsPCVersionHigherThan75(rctx.PCVersion) {
			project, err = GetProjectV4(rctx, projectRef)
		} else {
			project, err = GetProjectV3(rctx, projectRef)
		}
		if err != nil {
			errorMsg := fmt.Errorf("error occurred while searching for project for VM %s: %w", vmName, err)
			log.Error(errorMsg, "error occurred while searching for project")
			r.markProjectAssignationFailed(rctx, errorMsg)
			return nil, errorMsg
		}
		return project, nil
	}

	// No project specified - PC < 7.6 doesn't support default project concept
	if !services.IsPCVersionHigherThan75(rctx.PCVersion) {
		log.Info("PC version < 7.6, no project specified - skipping project validation")
		return nil, nil
	}

	// Use default project for PC >= 7.6
	defaultProjectUUID, err := GetDefaultProjectUUID(rctx)
	if err != nil {
		errorMsg := fmt.Errorf("error occurred while getting default project: %v", err)
		log.Error(errorMsg, "error getting default project")
		r.markProjectAssignationFailed(rctx, errorMsg)
		return nil, errorMsg
	}
	internalName := nctx.InternalProjectName
	return &nctx.ProjectInfo{
		ExtID: &defaultProjectUUID,
		Name:  &internalName,
	}, nil
}

func (r *NutanixMachineReconciler) validateProjectPolicy(
	rctx *nctx.MachineContext,
	effectiveProject *nctx.ProjectInfo,
) error {
	log := ctrl.LoggerFrom(rctx.Context)

	switch rctx.ProjectPolicy {
	case CAPXProjectPolicyUnrestricted:
		return nil

	case CAPXProjectPolicyDefaultOnly:
		defaultUUID, err := GetDefaultProjectUUID(rctx)
		if err != nil {
			errorMsg := fmt.Errorf("failed to get default project for policy validation: %w", err)
			log.Error(errorMsg, "error getting default project")
			r.markProjectAssignationFailed(rctx, errorMsg)
			return errorMsg
		}
		if effectiveProject != nil && *effectiveProject.ExtID != defaultUUID {
			errorMsg := fmt.Errorf("project policy violation: machine %s uses project %q but cluster policy requires default project %s",
				rctx.NutanixMachine.Name, *effectiveProject.Name, defaultUUID)
			log.Error(errorMsg, "project policy violation attempt")
			r.markProjectAssignationFailed(rctx, errorMsg)
			return services.NewTerminalError(errorMsg.Error())
		}
		return nil

	case CAPXProjectPolicySingleProject:
		policyProjectUUID, ok := rctx.Cluster.Annotations[CAPXProjectUUIDAnnotation]
		if !ok {
			errorMsg := fmt.Errorf("single-project policy requires %s annotation on the Cluster", CAPXProjectUUIDAnnotation)
			log.Error(errorMsg, "missing project-uuid annotation for single-project policy")
			r.markProjectAssignationFailed(rctx, errorMsg)
			return services.NewTerminalError(errorMsg.Error())
		}

		if effectiveProject != nil && *effectiveProject.ExtID != policyProjectUUID {
			errorMsg := fmt.Errorf("single-project policy violation: machine %s uses project %q but cluster policy requires project with uuid %q",
				rctx.NutanixMachine.Name, *effectiveProject.Name, policyProjectUUID)
			log.Error(errorMsg, "project policy violation attempt")
			r.markProjectAssignationFailed(rctx, errorMsg)
			return services.NewTerminalError(errorMsg.Error())
		}
		return nil

	default:
		errorMsg := fmt.Errorf("invalid project policy %q", rctx.ProjectPolicy)
		log.Error(errorMsg, "unknown project policy")
		r.markProjectAssignationFailed(rctx, errorMsg)
		return services.NewTerminalError(errorMsg.Error())
	}
}

func (r *NutanixMachineReconciler) addVMToProject(rctx *nctx.MachineContext, vm *vmmconfig.Vm, projectExtID *string) error {
	log := ctrl.LoggerFrom(rctx.Context)
	vmName := rctx.Machine.Name

	if vm == nil {
		errorMsg := fmt.Errorf("VM cannot be nil when adding VM %s to project", vmName)
		log.Error(errorMsg, "failed to add vm to project")
		r.markProjectAssignationFailed(rctx, errorMsg)
		return errorMsg
	}
	// PC < 7.6 has no project concept; skip project assignment.
	if projectExtID == nil {
		log.V(1).Info(fmt.Sprintf("No project to assign for VM %s (PC < 7.6)", vmName))
		return nil
	}

	projRef := vmmconfig.NewProjectReference()
	projRef.ExtId = projectExtID
	vm.Project = projRef

	v1beta1conditions.MarkTrue(rctx.NutanixMachine, infrav1.ProjectAssignedCondition)
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:   string(infrav1.ProjectAssignedCondition),
		Status: metav1.ConditionTrue,
		Reason: infrav1.Succeeded,
	})
	return nil
}

func (r *NutanixMachineReconciler) markProjectAssignationFailed(rctx *nctx.MachineContext, err error) {
	v1beta1conditions.MarkFalse(rctx.NutanixMachine, infrav1.ProjectAssignedCondition, infrav1.ProjectAssignationFailed, capiv1beta1.ConditionSeverityError, "%s", err.Error())
	v1beta2conditions.Set(rctx.NutanixMachine, metav1.Condition{
		Type:    string(infrav1.ProjectAssignedCondition),
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.ProjectAssignationFailed,
		Message: err.Error(),
	})
}

func (r *NutanixMachineReconciler) GetSubnetAndPEUUIDs(rctx *nctx.MachineContext, effectiveProject *nctx.ProjectInfo, resourceGroup *multidomainModels.ResourceGroup) (string, []string, error) {
	if rctx == nil {
		return "", nil, fmt.Errorf("cannot create machine config if machine context is nil")
	}

	peUUID, err := services.GetPEUUID(rctx.Context, rctx.ConvergedClient, resourceGroup, rctx.NutanixMachine.Spec.Cluster.Name, rctx.NutanixMachine.Spec.Cluster.UUID)
	if err != nil {
		return "", nil, err
	}

	subnetUUIDs, err := services.GetSubnetUUIDList(rctx.Context, rctx.ConvergedClient, rctx.NutanixMachine.Spec.Subnets, peUUID, effectiveProject, rctx.PCVersion)
	if err != nil {
		return "", nil, err
	}

	return peUUID, subnetUUIDs, nil
}

// uncachedGetClient serves Get from an API reader so the patch helper's conflict
// retry observes the live resourceVersion. Writes stay on the embedded client.
type uncachedGetClient struct {
	client.Client
	reader client.Reader
}

func (c uncachedGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}

// patchClusterCategoryCondition reads the NutanixCluster directly from the API server
// (bypassing the cache) so the skip/mutate decision is based on authoritative state, then
// patches it via the CAPI patch helper. The helper performs its own optimistic-locked,
// conflict-retrying write of the conditions, so parallel machine reconciles do not race on
// the shared object. mutate returns false to skip the patch (no-op).
func (r *NutanixMachineReconciler) patchClusterCategoryCondition(
	ctx context.Context,
	key client.ObjectKey,
	mutate func(*infrav1.NutanixCluster) bool,
) error {
	// Read uncached so a True just written by a sibling machine reconcile is observed, instead
	// of a stale informer-cache copy that would trigger a redundant patch.
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}

	nc := &infrav1.NutanixCluster{}
	if err := reader.Get(ctx, key, nc); err != nil {
		return err
	}
	// Hand the patch helper a client whose Get delegates to the uncached reader. The helper
	// runs its own optimistic-locked conflict-retry loop and re-Gets the object on every
	// attempt; without this, those re-reads hit the stale informer cache and keep observing the
	// same resourceVersion, so all internal retries conflict and the write ultimately fails.
	// Writes stay on r.Client.
	ph, err := v1beta1patch.NewHelper(nc, uncachedGetClient{Client: r.Client, reader: reader})
	if err != nil {
		return fmt.Errorf("failed to init patch helper for NutanixCluster %s/%s: %w", nc.Namespace, nc.Name, err)
	}
	if !mutate(nc) {
		return nil
	}
	if err := ph.Patch(ctx, nc); err != nil {
		return fmt.Errorf("failed to patch ClusterCategoryCreatedCondition on NutanixCluster %s/%s: %w", nc.Namespace, nc.Name, err)
	}
	return nil
}

// markClusterCategoryCreated sets ClusterCategoryCreatedCondition=True on the
// owning NutanixCluster after default categories are created/found.
func (r *NutanixMachineReconciler) markClusterCategoryCreated(rctx *nctx.MachineContext) error {
	if v1beta1conditions.IsTrue(rctx.NutanixCluster, infrav1.ClusterCategoryCreatedCondition) {
		return nil
	}

	if err := r.patchClusterCategoryCondition(rctx.Context, client.ObjectKeyFromObject(rctx.NutanixCluster), func(nc *infrav1.NutanixCluster) bool {
		if v1beta1conditions.IsTrue(nc, infrav1.ClusterCategoryCreatedCondition) {
			return false
		}
		v1beta1conditions.MarkTrue(nc, infrav1.ClusterCategoryCreatedCondition)
		v1beta2conditions.Set(nc, metav1.Condition{
			Type:   string(infrav1.ClusterCategoryCreatedCondition),
			Status: metav1.ConditionTrue,
			Reason: infrav1.Succeeded,
		})
		return true
	}); err != nil {
		return err
	}

	// Mirror onto the local copy so later calls in this reconcile short-circuit.
	v1beta1conditions.MarkTrue(rctx.NutanixCluster, infrav1.ClusterCategoryCreatedCondition)
	return nil
}

// markClusterCategoryCreationFailed sets ClusterCategoryCreatedCondition=False
// with reason ClusterCategoryCreationFailed. Skipped if already True so a
// transient failure on one machine doesn't downgrade a prior success.
func (r *NutanixMachineReconciler) markClusterCategoryCreationFailed(rctx *nctx.MachineContext, cause error) error {
	if v1beta1conditions.IsTrue(rctx.NutanixCluster, infrav1.ClusterCategoryCreatedCondition) {
		return nil
	}

	return r.patchClusterCategoryCondition(rctx.Context, client.ObjectKeyFromObject(rctx.NutanixCluster), func(nc *infrav1.NutanixCluster) bool {
		if v1beta1conditions.IsTrue(nc, infrav1.ClusterCategoryCreatedCondition) {
			return false
		}
		v1beta1conditions.MarkFalse(nc, infrav1.ClusterCategoryCreatedCondition, infrav1.ClusterCategoryCreationFailed, capiv1beta1.ConditionSeverityError, "%s", cause.Error())
		v1beta2conditions.Set(nc, metav1.Condition{
			Type:    string(infrav1.ClusterCategoryCreatedCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.ClusterCategoryCreationFailed,
			Message: cause.Error(),
		})
		return true
	})
}
