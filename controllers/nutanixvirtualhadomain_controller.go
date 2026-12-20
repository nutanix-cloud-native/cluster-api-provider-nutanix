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
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	kapierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/utils/ptr"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	nutanixclient "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/client"
	nctx "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/context"
	capxmetrics "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/metrics"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/services"
	"github.com/nutanix-cloud-native/prism-go-client/converged"
	v4Converged "github.com/nutanix-cloud-native/prism-go-client/converged/v4"
)

const (
	// VHADomainDefaultCategoryKey is the default vHADomain category key (shared across all clusters).
	VHADomainDefaultCategoryKey = "k8s-vha-native-site"

	// vhaDefaultMovementGroup is the name of the single movement group generated for a vHA domain.
	vhaDefaultMovementGroup = "default"

	// prismNameMaxLen is Prism Central's maximum length for category values.
	prismNameMaxLen = 64

	// vhaResyncInterval is how often a successfully-reconciled vHADomain is re-enqueued so that its
	// Prism Central resources (categories, protection policy, recovery plans) are re-validated.
	// Those resources live in Prism Central and cannot be watched, so periodic requeue is used to
	// detect and heal out-of-band deletion/drift.
	vhaResyncInterval = 5 * time.Minute
)

// NutanixVirtualHADomainReconciler reconciles a NutanixVirtualHADomain object
type NutanixVirtualHADomainReconciler struct {
	client.Client
	SecretInformer    coreinformers.SecretInformer
	ConfigMapInformer coreinformers.ConfigMapInformer
	Scheme            *runtime.Scheme
	controllerConfig  *ControllerConfig
}

func NewNutanixVirtualHADomainReconciler(client client.Client, secretInformer coreinformers.SecretInformer, configMapInformer coreinformers.ConfigMapInformer, scheme *runtime.Scheme, copts ...ControllerConfigOpts) (*NutanixVirtualHADomainReconciler, error) {
	controllerConf := &ControllerConfig{}
	for _, opt := range copts {
		if err := opt(controllerConf); err != nil {
			return nil, err
		}
	}

	return &NutanixVirtualHADomainReconciler{
		Client:            client,
		SecretInformer:    secretInformer,
		ConfigMapInformer: configMapInformer,
		Scheme:            scheme,
		controllerConfig:  controllerConf,
	}, nil
}

// SetupWithManager sets up the NutanixVirtualHADomain controller with the Manager.
func (r *NutanixVirtualHADomainReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	copts := controller.Options{
		MaxConcurrentReconciles: r.controllerConfig.MaxConcurrentReconciles,
		RateLimiter:             r.controllerConfig.RateLimiter,
		SkipNameValidation:      ptr.To(r.controllerConfig.SkipNameValidation),
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("nutanixvirtualhadomain-controller").
		For(&infrav1.NutanixVirtualHADomain{}).
		WithOptions(copts).
		Complete(r)
}

// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixvirtualhadomains,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixvirtualhadomains/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=nutanixvirtualhadomains/finalizers,verbs=get;update;patch

func (r *NutanixVirtualHADomainReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, reterr error) {
	log := ctrl.LoggerFrom(ctx)
	log.Info("Reconciling the NutanixVirtualHADomain")

	// Fetch the NutanixVirtualHADomain object
	vHADomain, err := getNutanixVHADomainObject(ctx, r.Client, req.Name, req.Namespace)
	if err != nil {
		if kapierrors.IsNotFound(err) {
			log.V(1).Info("NutanixVirtualHADomain not found, likely already deleted")
			return reconcile.Result{}, nil
		}
		log.Error(err, "Failed at reconciling")
		return reconcile.Result{}, err
	}

	// keep the original object for restoring its spec if reconciling fails
	vHADomainOrig := vHADomain.DeepCopy()

	// Initialize the patch helper.
	patchHelper, err := patch.NewHelper(vHADomain, r.Client)
	if err != nil {
		log.Error(err, "Failed to configure the patch helper")
		return ctrl.Result{Requeue: true}, nil
	}

	defer func() {
		// Always attempt to Patch the NutanixVirtualHADomain object and its status after each reconciliation.
		if err := patchHelper.Patch(ctx, vHADomain); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
			log.Error(reterr, "Failed to patch NutanixVirtualHADomain")
		} else {
			log.Info("Patched NutanixVirtualHADomain", "status", vHADomain.Status, "finalizers", vHADomain.Finalizers)
		}
	}()

	if annotations.HasPaused(vHADomain) {
		log.V(1).Info("NutanixVirtualHADomain is paused")
		return reconcile.Result{}, nil
	}

	// Fetch the CAPI Cluster.
	cluster, err := capiutil.GetClusterFromMetadata(ctx, r.Client, vHADomain.ObjectMeta)
	if err != nil {
		log.Error(err, "vHADomain is missing cluster label or cluster does not exist")
		return reconcile.Result{}, err
	}

	// Fetch the NutanixCluster
	ntnxCluster := &infrav1.NutanixCluster{}
	nclKey := client.ObjectKey{
		Namespace: cluster.Namespace,
		Name:      cluster.Spec.InfrastructureRef.Name,
	}
	if err = r.Get(ctx, nclKey, ntnxCluster); err != nil {
		log.Error(err, "Failed to fetch the NutanixCluster")
		return reconcile.Result{}, err
	}

	// Set the NutanixCluster as the vHADomain's controller owner if not set yet
	hasOwner, err := ctrlutil.HasOwnerReference(vHADomain.OwnerReferences, ntnxCluster, r.Scheme)
	if err != nil {
		log.Error(err, "Failed to check if the NutanixCluster is the owner")
		return reconcile.Result{}, err
	}
	if !hasOwner {
		if err = ctrlutil.SetControllerReference(ntnxCluster, vHADomain, r.Scheme); err != nil {
			log.Error(err, "Failed to set the NutanixCluster as the owner of the vHADomain")
			return reconcile.Result{}, err
		}
	}

	v3Client, err := getPrismCentralClientForCluster(ctx, ntnxCluster, r.SecretInformer, r.ConfigMapInformer)
	if err != nil {
		log.Error(err, "error occurred while fetching prism central client")
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpPCClientInit, err, false)
		return reconcile.Result{}, err
	}
	convergedClient, err := getPrismCentralConvergedV4ClientForCluster(ctx, ntnxCluster, r.SecretInformer, r.ConfigMapInformer)
	if err != nil {
		log.Error(err, "error occurred while fetching prism central converged client")
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpPCClientInit, err, false)
		return reconcile.Result{}, err
	}
	rctx := &nctx.VHADomainContext{
		Context:         ctx,
		Cluster:         cluster,
		NutanixCluster:  ntnxCluster,
		VHADomain:       vHADomain,
		NutanixClient:   v3Client,
		ConvergedClient: convergedClient,
	}

	// Handle deletion once the owning Cluster/NutanixCluster and the Prism Central
	// clients have been resolved, mirroring the NutanixCluster/NutanixMachine
	// reconcilers. The owners (and their PC credentials) are guaranteed to still
	// exist here: the NutanixCluster reconciler blocks removal of its own finalizer
	// until all owned vHADomains have been deleted.
	if !vHADomain.DeletionTimestamp.IsZero() {
		if err = r.reconcileDelete(rctx); err != nil {
			log.Error(err, "failed at deletion reconciling")
		}
		return ctrl.Result{}, err
	}

	if err = r.reconcileNormal(rctx); err != nil {
		log.Error(err, "failed at normal reconciling, restore to original spec.")
		return restoreSpecAfterReconcileNormalError(vHADomain, vHADomainOrig, err)
	}

	// Periodically re-enqueue so the vHADomain's Prism Central resources are re-validated. PC
	// resources cannot be watched, so this requeue is what detects out-of-band deletion/drift.
	return ctrl.Result{RequeueAfter: vhaResyncInterval}, nil
}

// restoreSpecAfterReconcileNormalError restores the original Spec after a failed
// reconcileNormal and maps err to the Reconcile result.
func restoreSpecAfterReconcileNormalError(vHADomain, vHADomainOrig *infrav1.NutanixVirtualHADomain, err error) (ctrl.Result, error) {
	// Spec restore discards incomplete generated Spec (e.g. partial MovementGroups).
	// Preserve a ProtectionPolicy UUID recorded mid-reconcile so the deferred patch
	// can still retry a failed mid-reconcile Spec patch; without this, Spec restore
	// would wipe the in-memory identity and force recovery onto name re-find /
	// request-id replay alone.
	recordedPP := vHADomain.Spec.ProtectionPolicy
	vHADomain.Spec = vHADomainOrig.Spec
	if recordedPP != nil && recordedPP.IsUUID() {
		vHADomain.Spec.ProtectionPolicy = recordedPP
	}
	// Terminal errors skip exponential backoff but still requeue at the resync
	// interval, so periodic PC re-validation keeps running and a manual reset of
	// the failure budget (see terminalProtectionPolicyCreateError) is picked up.
	if isTerminalReconcileError(err) {
		return ctrl.Result{RequeueAfter: vhaResyncInterval}, nil
	}
	if requeueAfter, ok := requeueAfterFromError(err); ok {
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	return ctrl.Result{}, err
}

func (r *NutanixVirtualHADomainReconciler) reconcileDelete(rctx *nctx.VHADomainContext) error {
	log := ctrl.LoggerFrom(rctx.Context)
	log.Info("Handling NutanixVirtualHADomain deletion")

	// A vHADomain may only be deleted once its owning Cluster and NutanixCluster are
	// themselves in deletion. This prevents a stray vHADomain deletion from tearing
	// down the Prism Central resources still protecting a live cluster's VMs.
	var blockingErrs []error
	if rctx.Cluster != nil && rctx.Cluster.DeletionTimestamp.IsZero() {
		blockingErrs = append(blockingErrs, fmt.Errorf("cluster %s is not in deletion", rctx.Cluster.Name))
	}
	if rctx.NutanixCluster != nil && rctx.NutanixCluster.DeletionTimestamp.IsZero() {
		blockingErrs = append(blockingErrs, fmt.Errorf("NutanixCluster %s is not in deletion", rctx.NutanixCluster.Name))
	}
	if len(blockingErrs) > 0 {
		err := errors.Join(blockingErrs...)
		conditions.Set(rctx.VHADomain, metav1.Condition{
			Type:    infrav1.VHADomainSafeForDeletionCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.VHADomainOwnerNotInDeletion,
			Message: err.Error(),
		})

		log.Error(err, "cannot delete the vHADomain since its corresponding Cluster/NutanixCluster is not in deletion")
		return err
	}

	// Clean up the Prism Central resources (recovery plans, protection policy,
	// categories) backing this vHADomain.
	if err := r.deleteVHADomainPCResources(rctx); err != nil {
		e1 := fmt.Errorf("failed to clean up vHADomain PC resources: %w", err)
		conditions.Set(rctx.VHADomain, metav1.Condition{
			Type:    infrav1.VHADomainSafeForDeletionCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.VHADomainFailedCleanup,
			Message: e1.Error(),
		})

		log.Error(e1, "cannot delete the vHADomain")
		return e1
	}

	// The owning Cluster/NutanixCluster is in deletion and the PC resources have
	// been cleaned up, so the object is now safe for deletion.
	conditions.Set(rctx.VHADomain, metav1.Condition{
		Type:   infrav1.VHADomainSafeForDeletionCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.VHADomainCleanupSucceeded,
	})

	// Remove the finalizer from the NutanixVirtualHADomain object
	ctrlutil.RemoveFinalizer(rctx.VHADomain, infrav1.NutanixVirtualHADomainFinalizer)
	log.Info("Removed finalizer from the vHADomain object", "finalizer", infrav1.NutanixVirtualHADomainFinalizer)

	return nil
}

func (r *NutanixVirtualHADomainReconciler) reconcileNormal(rctx *nctx.VHADomainContext) (reterr error) {
	log := ctrl.LoggerFrom(rctx.Context)
	log.Info("Handling NutanixVirtualHADomain reconciling")

	// Any error from reconciliation means the domain is not ready.
	defer func() {
		if reterr != nil {
			rctx.VHADomain.Status.Ready = false
		}
	}()

	// Add finalizer first if not present to avoid a race between init and delete.
	if !ctrlutil.ContainsFinalizer(rctx.VHADomain, infrav1.NutanixVirtualHADomainFinalizer) {
		if ctrlutil.AddFinalizer(rctx.VHADomain, infrav1.NutanixVirtualHADomainFinalizer) {
			log.Info("Added the finalizer to the object", "finalizers", rctx.VHADomain.Finalizers)
			return nil
		}
	}

	namespace := rctx.VHADomain.Namespace

	// fetch NutanixMetro and its failureDomain CRs
	metroObj, err := getNutanixMetroObject(rctx.Context, r.Client, rctx.VHADomain.Spec.MetroRef.Name, namespace)
	if err != nil {
		return err
	}

	failureDomains := make([]*infrav1.NutanixFailureDomain, 0, len(metroObj.Spec.FailureDomains))
	for _, fdRef := range metroObj.Spec.FailureDomains {
		fd, err := getNutanixFailureDomainObject(rctx.Context, r.Client, fdRef.Name, namespace)
		if err != nil {
			return err
		}
		failureDomains = append(failureDomains, fd)
	}

	// Get or create the PC resources of the vHA domain and persist their UUIDs in the spec.
	if err := r.ensureVHADomainPCResources(rctx, failureDomains); err != nil {
		return err
	}

	// Compute readiness from the (now resolved) spec.
	allGroupsReady := len(rctx.VHADomain.Spec.MovementGroups) > 0
	for i := range rctx.VHADomain.Spec.MovementGroups {
		movementGroup := rctx.VHADomain.Spec.MovementGroups[i]
		groupReady := len(movementGroup.CategoryRecoveryPlans) > 0
		for j := range movementGroup.CategoryRecoveryPlans {
			if movementGroup.CategoryRecoveryPlans[j].RecoveryPlan.String() == "" {
				groupReady = false
			}
		}
		if !groupReady {
			allGroupsReady = false
		}
	}

	rctx.VHADomain.Status.Ready = rctx.VHADomain.Spec.ProtectionPolicy != nil &&
		rctx.VHADomain.Spec.ProtectionPolicy.String() != "" &&
		allGroupsReady

	return nil
}

// ensureVHADomainPCResources creates or validates the PC resources (categories,
// protection policy, recovery plans) for the vHA domain. All resources are
// derived entirely from the metro's failure domains; any user-provided
// movementGroups/protectionGroup are ignored and overwritten with the
// controller-generated values.
//
// When the vHADomain is already ready, the function instead validates that the
// generated PC resources still exist in Prism Central and sets the
// VHADomainPCResourcesValidated condition accordingly.
func (r *NutanixVirtualHADomainReconciler) ensureVHADomainPCResources(
	rctx *nctx.VHADomainContext,
	failureDomains []*infrav1.NutanixFailureDomain,
) error {
	log := ctrl.LoggerFrom(rctx.Context)

	// A vHA domain spans exactly the two prism elements of its metro.
	if len(failureDomains) != 2 {
		return fmt.Errorf("vHA domain requires a metro with exactly 2 failure domains, got %d", len(failureDomains))
	}

	// Pair the two failure domains' subnets by L2 network (network layer, VLAN
	// ID/VNI and CIDR). Only subnets that have a matching peer on the other PE are
	// kept; any extra, unpaired subnet on either failure domain is ignored. The
	// returned subnetNames are aligned so subnetNames[0][j] and subnetNames[1][j]
	// describe the same L2 network on their respective PEs. This runs before the
	// ready short-circuit so a metro whose subnets no longer share any L2 network
	// fails reconciliation even after the vHA domain has been marked ready.
	subnetNames, err := services.PairVHADomainSubnetsByL2(rctx.Context, rctx.ConvergedClient, failureDomains)
	if err != nil {
		noteVHA(capxmetrics.OpSubnetPE, err)
		return err
	}

	if rctx.VHADomain.Status.Ready {
		log.Info("vHADomain is ready, validating PC resources still exist")
		return r.validateVHADomainPCResources(rctx, failureDomains)
	}

	// Resolve the PE UUID and name for each failure domain, preserving the metro's
	// failure-domain ordering (used as the per-PE index for the generated categories
	// and recovery plans). subnetNames is aligned to that same order: subnetNames[i][j]
	// is failureDomains[i]'s subnet in L2 pair j.
	peUUIDs := make([]string, len(failureDomains))
	peNames := make([]string, len(failureDomains))
	for i, fd := range failureDomains {
		// VHA domains always use the default project (nil resource group)
		peUUID, err := services.GetPEUUID(rctx.Context, rctx.ConvergedClient, nil,
			fd.Spec.PrismElementCluster.Name, fd.Spec.PrismElementCluster.UUID)
		if err != nil {
			err = fmt.Errorf("failed to get PE UUID for failure domain %s: %w", fd.Name, err)
			noteVHA(capxmetrics.OpSubnetPE, err)
			return err
		}
		peUUIDs[i] = peUUID
		peNames[i] = fd.Spec.PrismElementCluster.String()
	}

	azURL, err := services.GetDomainManagerExtId(rctx.Context, rctx.ConvergedClient)
	if err != nil {
		err = fmt.Errorf("failed to get local availability zone URL: %w", err)
		noteVHA(capxmetrics.OpRecoveryPlan, err)
		return err
	}

	// Determine the movement groups to reconcile. User-provided group names are
	// preserved (their contents are regenerated); when none are provided a single
	// "default" group is synthesized. Names are sorted for deterministic ordering.
	groupNames := make([]string, 0, len(rctx.VHADomain.Spec.MovementGroups))
	for i := range rctx.VHADomain.Spec.MovementGroups {
		groupNames = append(groupNames, rctx.VHADomain.Spec.MovementGroups[i].Name)
	}
	if len(groupNames) == 0 {
		groupNames = append(groupNames, vhaDefaultMovementGroup)
	}
	sort.Strings(groupNames)

	// Generate one category and one recovery plan per failure domain, per group.
	// All categories are collected so the protection policy can tag them.
	movementGroups := make([]infrav1.NutanixMovementGroup, 0, len(groupNames))
	allCategories := make([]infrav1.NutanixCategoryIdentifier, 0, len(groupNames)*len(failureDomains))
	for _, group := range groupNames {
		categories, err := r.getOrCreateVHADomainGroupCategories(rctx, group, failureDomains)
		if err != nil {
			return err
		}
		allCategories = append(allCategories, categories...)

		categoryRecoveryPlans := make([]infrav1.NutanixCategoryRecoveryPlan, len(failureDomains))
		for i, fd := range failureDomains {
			categoryRecoveryPlans[i] = infrav1.NutanixCategoryRecoveryPlan{
				Category:         categories[i],
				FailureDomainRef: corev1.LocalObjectReference{Name: fd.Name},
			}
		}
		movementGroups = append(movementGroups, infrav1.NutanixMovementGroup{
			Name:                  group,
			CategoryRecoveryPlans: categoryRecoveryPlans,
		})
	}

	// Generate and ensure the protection policy (synchronous replication, RPO=0)
	// tagged with all generated categories across the two PEs.
	protectionPolicy, err := r.getOrCreateVHADomainProtectionPolicy(rctx, allCategories, peUUIDs)
	if err != nil {
		return err
	}

	// Generate and ensure one recovery plan per failure domain, per group, and
	// store the resolved UUID back into the corresponding mapping.
	recoveryPlanCount := 0
	for gi := range movementGroups {
		group := movementGroups[gi].Name
		for i := range movementGroups[gi].CategoryRecoveryPlans {
			recoveryPlan, err := r.getOrCreateVHADomainRecoveryPlan(rctx, group, peUUIDs, peNames, subnetNames, i, azURL)
			if err != nil {
				return err
			}
			movementGroups[gi].CategoryRecoveryPlans[i].RecoveryPlan = *recoveryPlan
			recoveryPlanCount++
		}
	}

	// Persist the generated resources back into the spec.
	rctx.VHADomain.Spec.MovementGroups = movementGroups
	rctx.VHADomain.Spec.ProtectionPolicy = protectionPolicy

	conditions.Set(rctx.VHADomain, metav1.Condition{
		Type:   infrav1.VHADomainPCResourcesValidatedCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.VHADomainPCResourcesValidReason,
	})

	log.Info("Successfully ensured vHADomain PC resources",
		"movementGroups", len(movementGroups),
		"categories", len(allCategories),
		"protectionPolicy", protectionPolicy.DisplayString(),
		"recoveryPlans", recoveryPlanCount)

	return nil
}

// validateVHADomainPCResources verifies that all PC resources referenced by the
// vHADomain spec still exist in Prism Central (categories, protection policy,
// recovery plans). The result is reflected in the VHADomainPCResourcesValidated
// condition.
func (r *NutanixVirtualHADomainReconciler) validateVHADomainPCResources(
	rctx *nctx.VHADomainContext,
	failureDomains []*infrav1.NutanixFailureDomain,
) error {
	log := ctrl.LoggerFrom(rctx.Context)
	var validationErrors []error

	fdIndexByName := make(map[string]int, len(failureDomains))
	for idx, fd := range failureDomains {
		fdIndexByName[fd.Name] = idx
	}

	seen := make(map[string]struct{})
	for _, movementGroup := range rctx.VHADomain.Spec.MovementGroups {
		for i := range movementGroup.CategoryRecoveryPlans {
			category := movementGroup.CategoryRecoveryPlans[i].Category
			key := category.Key + "/" + category.Value
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			found, err := getCategory(rctx.Context, rctx.ConvergedClient, category.Key, category.Value)
			if err != nil {
				validationErrors = append(validationErrors,
					fmt.Errorf("failed to validate category %s/%s: %w", category.Key, category.Value, err))
				continue
			}
			if found == nil {
				validationErrors = append(validationErrors,
					fmt.Errorf("category %s/%s no longer exists in Prism Central", category.Key, category.Value))
			}
		}
	}

	if pp := rctx.VHADomain.Spec.ProtectionPolicy; pp != nil {
		if err := r.validateProtectionPolicyExists(rctx, pp); err != nil {
			capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, err, false)
			validationErrors = append(validationErrors, err)
		}
	}

	for _, movementGroup := range rctx.VHADomain.Spec.MovementGroups {
		groupName := movementGroup.Name
		for i := range movementGroup.CategoryRecoveryPlans {
			crp := movementGroup.CategoryRecoveryPlans[i]
			idx, ok := fdIndexByName[crp.FailureDomainRef.Name]
			if !ok {
				validationErrors = append(validationErrors,
					fmt.Errorf("movementGroup %s: failureDomainRef %q is not part of metro %q",
						groupName, crp.FailureDomainRef.Name, rctx.VHADomain.Spec.MetroRef.Name))
				continue
			}
			if err := r.validateRecoveryPlanExists(rctx, &crp.RecoveryPlan, groupName, idx); err != nil {
				capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, err, false)
				validationErrors = append(validationErrors, err)
			}
		}
	}

	if len(validationErrors) > 0 {
		joinedErr := errors.Join(validationErrors...)
		errMsg := joinedErr.Error()
		log.Info("vHADomain PC resources validation failed", "errors", errMsg)
		rctx.VHADomain.Status.Ready = false
		conditions.Set(rctx.VHADomain, metav1.Condition{
			Type:    infrav1.VHADomainPCResourcesValidatedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.VHADomainPCResourcesValidationFailedReason,
			Message: errMsg,
		})
		return joinedErr
	}

	log.V(1).Info("All vHADomain PC resources validated successfully")
	conditions.Set(rctx.VHADomain, metav1.Condition{
		Type:   infrav1.VHADomainPCResourcesValidatedCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.VHADomainPCResourcesValidReason,
	})
	return nil
}

func (r *NutanixVirtualHADomainReconciler) validateProtectionPolicyExists(
	rctx *nctx.VHADomainContext,
	pp *infrav1.NutanixResourceIdentifier,
) error {
	display := pp.DisplayString()
	if pp.IsUUID() {
		_, err := rctx.ConvergedClient.DataPolicies.ProtectionPolicies.Get(rctx.Context, *pp.UUID)
		if err == nil {
			return nil
		}
		if converged.IsNotFound(err) {
			return fmt.Errorf("protection policy %s no longer exists in Prism Central", display)
		}
		return fmt.Errorf("failed to validate protection policy %s: %w", display, err)
	}
	if pp.IsName() {
		found, err := services.FindProtectionPolicyByName(rctx.Context, rctx.ConvergedClient, *pp.Name)
		if err != nil {
			return fmt.Errorf("failed to validate protection policy %s: %w", display, err)
		}
		if found == nil {
			return fmt.Errorf("protection policy %s no longer exists in Prism Central", display)
		}
	}
	return nil
}

func (r *NutanixVirtualHADomainReconciler) validateRecoveryPlanExists(
	rctx *nctx.VHADomainContext,
	rp *infrav1.NutanixResourceIdentifier,
	group string,
	idx int,
) error {
	display := rp.DisplayString()
	if rp.IsUUID() {
		_, err := rctx.NutanixClient.V3.GetRecoveryPlan(rctx.Context, *rp.UUID)
		if err == nil {
			return nil
		}
		if strings.Contains(fmt.Sprint(err), "ENTITY_NOT_FOUND") {
			return fmt.Errorf("recovery plan %s no longer exists in Prism Central", display)
		}
		return fmt.Errorf("failed to validate recovery plan %s: %w", display, err)
	}
	rpName := vhaRecoveryPlanName(rctx.VHADomain.Name, group, idx)
	found, err := services.FindRecoveryPlanByName(rctx.Context, rctx.NutanixClient.V3, rpName)
	if err != nil {
		return fmt.Errorf("failed to validate recovery plan %s: %w", display, err)
	}
	if found == nil {
		return fmt.Errorf("recovery plan %s no longer exists in Prism Central", display)
	}
	return nil
}

// vhaCategoryValue returns the category value generated for a vHA domain's
// movement group at the given prism-element index. The category key is shared
// across all clusters (VHADomainDefaultCategoryKey).
func vhaCategoryValue(vHADomainName, group string, idx int) (string, error) {
	value := fmt.Sprintf("k8s-vha-capx-%s-%s-%d", vHADomainName, group, idx)
	if len(value) > prismNameMaxLen {
		return "", fmt.Errorf("generated category value %q is %d characters; Prism Central limits category values to %d", value, len(value), prismNameMaxLen)
	}
	return value, nil
}

// vhaRecoveryPlanName returns the recovery plan name generated for a vHA domain's
// movement group at the given primary prism-element index.
func vhaRecoveryPlanName(vHADomainName, group string, idx int) string {
	return fmt.Sprintf("k8s-vha-capx-%s-%s-%d", vHADomainName, group, idx)
}

// vhaProtectionPolicyName returns the protection policy name generated for a vHA domain.
func vhaProtectionPolicyName(vHADomainName string) string {
	return fmt.Sprintf("k8s-vha-capx-%s", vHADomainName)
}

// getOrCreateVHADomainGroupCategories generates one category per failure domain
// for the given movement group (keyed by VHADomainDefaultCategoryKey, valued by
// the group name and the failure domain's index in the metro) and ensures it
// exists in Prism Central. The returned categories are ordered to match the
// failure domains.
func (r *NutanixVirtualHADomainReconciler) getOrCreateVHADomainGroupCategories(
	rctx *nctx.VHADomainContext,
	group string,
	failureDomains []*infrav1.NutanixFailureDomain,
) ([]infrav1.NutanixCategoryIdentifier, error) {
	log := ctrl.LoggerFrom(rctx.Context)

	categories := make([]infrav1.NutanixCategoryIdentifier, 0, len(failureDomains))
	for i := range failureDomains {
		categoryVal, err := vhaCategoryValue(rctx.VHADomain.Name, group, i)
		if err != nil {
			err = fmt.Errorf("movementGroup %s: %w", group, err)
			noteVHA(capxmetrics.OpCategory, err)
			return nil, err
		}
		ci := infrav1.NutanixCategoryIdentifier{
			Key:   VHADomainDefaultCategoryKey,
			Value: categoryVal,
		}
		if _, err := getOrCreateCategory(rctx.Context, rctx.ConvergedClient, &ci); err != nil {
			err = fmt.Errorf("movementGroup %s: failed to get or create category %s/%s: %w", group, ci.Key, ci.Value, err)
			noteVHA(capxmetrics.OpCategory, err)
			return nil, err
		}
		categories = append(categories, ci)
		log.V(1).Info("Ensured vHA category", "group", group, "key", ci.Key, "value", ci.Value)
	}

	return categories, nil
}

// getRecordedVHADomainProtectionPolicy returns the policy recorded as a UUID in Spec
// when it still exists in Prism Central and its name matches the CAPX-managed name.
// It returns nil, nil when Spec has no UUID, the UUID is not found, or the fetched
// policy's name does not match ppName, so the caller falls back to name lookup.
// Spec.ProtectionPolicy is user-writable; adopting an unrelated live UUID would
// skip creating k8s-vha-capx-<name> and risk deleting that foreign policy on teardown.
func (r *NutanixVirtualHADomainReconciler) getRecordedVHADomainProtectionPolicy(
	rctx *nctx.VHADomainContext,
	ppName string,
) (*infrav1.NutanixResourceIdentifier, error) {
	pp := rctx.VHADomain.Spec.ProtectionPolicy
	if pp == nil || !pp.IsUUID() {
		return nil, nil
	}

	log := ctrl.LoggerFrom(rctx.Context)
	existing, err := rctx.ConvergedClient.DataPolicies.ProtectionPolicies.Get(rctx.Context, *pp.UUID)
	if err != nil {
		if !converged.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get protection policy %s by UUID: %w", *pp.UUID, err)
		}
		log.Info("Protection policy UUID from Spec not found in Prism Central; falling back to name lookup",
			"uuid", *pp.UUID, "name", ppName)
		return nil, nil
	}
	if existing == nil || existing.ExtId == nil {
		log.Info("Protection policy UUID from Spec not found in Prism Central; falling back to name lookup",
			"uuid", *pp.UUID, "name", ppName)
		return nil, nil
	}

	existingName := ""
	if existing.Name != nil {
		existingName = *existing.Name
	}
	if existingName != ppName {
		log.Info("Protection policy UUID from Spec does not match CAPX-managed name; falling back to name lookup",
			"uuid", *pp.UUID, "expectedName", ppName, "actualName", existingName)
		return nil, nil
	}

	log.Info("Protection policy already recorded in Spec", "name", ppName, "uuid", *existing.ExtId)
	// Best-effort hygiene: the policy is already recorded, so leftover create
	// annotations are clutter rather than a correctness problem.
	if clearErr := clearProtectionPolicyCreateAnnotations(r.Client, rctx); clearErr != nil {
		log.Error(clearErr, "failed to clear leftover protection policy create annotations after Spec UUID hit")
	}
	return &infrav1.NutanixResourceIdentifier{
		Type: infrav1.NutanixIdentifierUUID,
		UUID: existing.ExtId,
	}, nil
}

// getOrCreateVHADomainProtectionPolicy creates or retrieves the protection
// policy for the vHA domain. The policy protects VMs tagged with the vHA
// categories using synchronous replication (RPO=0) between the two PEs. The
// returned identifier is always resolved to a UUID.
//
// Lookup order mirrors getOrCreateVM: Spec UUID first, then deterministic name,
// then Create behind a durable Prism request-id. On create conflict or failure,
// a name re-find adopts an existing policy instead of leaving Spec empty.
// Confirmed Prism task failures clear the request-id and arm sticky backoff
// (mirroring VM create) so a terminal FAILED task is not replayed forever.
func (r *NutanixVirtualHADomainReconciler) getOrCreateVHADomainProtectionPolicy(
	rctx *nctx.VHADomainContext,
	categories []infrav1.NutanixCategoryIdentifier,
	peUUIDs []string,
) (*infrav1.NutanixResourceIdentifier, error) {
	log := ctrl.LoggerFrom(rctx.Context)
	ppName := vhaProtectionPolicyName(rctx.VHADomain.Name)

	if recorded, err := r.getRecordedVHADomainProtectionPolicy(rctx, ppName); err != nil || recorded != nil {
		return recorded, err
	}

	existing, err := services.FindProtectionPolicyByName(rctx.Context, rctx.ConvergedClient, ppName)
	if err != nil {
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, err, false)
		return nil, err
	}
	if existing != nil && existing.ExtId != nil {
		log.Info("Protection policy already exists", "name", ppName, "uuid", *existing.ExtId)
		// Ensure succeeded against a policy CAPX already created. This is not
		// existing_vm / already_absent; those reasons are reserved for machines.
		capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy)
		return adoptProtectionPolicyIdentity(r.Client, rctx, *existing.ExtId)
	}

	if len(peUUIDs) != 2 {
		err := fmt.Errorf("expected exactly 2 prism elements for the metro to create protection policy, got %d", len(peUUIDs))
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, err, false)
		return nil, err
	}

	if err := errIfProtectionPolicyCreateBackoffActive(rctx); err != nil {
		return nil, err
	}
	if failureCount := protectionPolicyCreateFailureCount(rctx.VHADomain); failureCount >= maxFailedProtectionPolicyCreateAttempts {
		// Re-record the condition on every short-circuit so a failed deferred status
		// patch on the transition into terminal still surfaces which annotation to remove.
		return nil, r.failProtectionPolicyCreate(rctx, failureCount,
			fmt.Errorf("protection policy create previously failed %d times; not retrying", failureCount))
	}

	requestID, err := getOrMintProtectionPolicyCreationRequestID(r.Client, rctx)
	if err != nil {
		return nil, err
	}

	pcExtId, err := services.GetDomainManagerExtId(rctx.Context, rctx.ConvergedClient)
	if err != nil {
		err = fmt.Errorf("failed to get Prism Central ExtId: %w", err)
		noteVHA(capxmetrics.OpProtectionPolicy, err)
		return nil, err
	}

	categoryExtIds := make([]string, 0, len(categories))
	for _, c := range categories {
		cat, err := getOrCreateCategory(rctx.Context, rctx.ConvergedClient, &infrav1.NutanixCategoryIdentifier{
			Key:   c.Key,
			Value: c.Value,
		})
		if err != nil {
			err = fmt.Errorf("failed to get category ExtId for %s/%s: %w", c.Key, c.Value, err)
			noteVHA(capxmetrics.OpProtectionPolicy, err)
			return nil, err
		}
		if cat.ExtId == nil {
			err = fmt.Errorf("category %s/%s has no ExtId", c.Key, c.Value)
			noteVHA(capxmetrics.OpProtectionPolicy, err)
			return nil, err
		}
		categoryExtIds = append(categoryExtIds, *cat.ExtId)
	}

	ppInput, err := services.BuildVHAProtectionPolicy(
		ppName,
		fmt.Sprintf("CAPX vHA domain protection policy for %s", rctx.VHADomain.Name),
		pcExtId,
		peUUIDs,
		categoryExtIds,
	)
	if err != nil {
		createErr := fmt.Errorf("failed to build protection policy %s: %w", ppName, err)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, createErr, false)
		return nil, createErr
	}

	createCtx := v4Converged.WithRequestID(rctx.Context, requestID)
	resp, err := rctx.ConvergedClient.DataPolicies.ProtectionPolicies.Create(createCtx, ppInput)
	if err != nil {
		return r.handleFailedProtectionPolicyCreate(rctx, ppName, err)
	}
	if resp == nil || resp.ExtId == nil {
		createErr := fmt.Errorf("protection policy %s created but response missing ExtId", ppName)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, createErr, false)
		return nil, createErr
	}

	log.Info("Created protection policy", "name", ppName, "uuid", *resp.ExtId)
	capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy)
	return adoptProtectionPolicyIdentity(r.Client, rctx, *resp.ExtId)
}

// handleFailedProtectionPolicyCreate decides what a failed protection-policy Create
// means after the synchronous Create+Wait returns an error:
//   - name hit: adopt the policy Prism left behind / already had.
//   - 401/403: keep the request-id and retry with controller-runtime backoff; the
//     credentials or permissions may be fixed (e.g. rotation) without a spec change.
//   - ClassTerminal (other than NotFound): clear the sticky request-id (replaying
//     would fail the same way) and stop retrying after recording the failure.
//   - ClassAccepted with no name hit: keep the request-id so a later reconcile can
//     replay or re-find once Prism's index catches up.
//   - confirmed Prism task failure or NotFound: clear the request-id and arm sticky
//     backoff so the next attempt mints a fresh idempotency key (mirror VM create).
//   - otherwise (timeout / lost response): keep the request-id so a later reconcile
//     replays the same Prism create.
func (r *NutanixVirtualHADomainReconciler) handleFailedProtectionPolicyCreate(
	rctx *nctx.VHADomainContext,
	ppName string,
	createErr error,
) (*infrav1.NutanixResourceIdentifier, error) {
	log := ctrl.LoggerFrom(rctx.Context)

	adopted, adoptErr := services.FindProtectionPolicyByName(rctx.Context, rctx.ConvergedClient, ppName)
	if adoptErr != nil {
		err := fmt.Errorf("failed to create protection policy %s: %w (re-find also failed: %v)", ppName, createErr, adoptErr)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, err, false)
		return nil, err
	}
	if adopted != nil && adopted.ExtId != nil {
		log.Info("Adopting protection policy found after Create error",
			"name", ppName, "uuid", *adopted.ExtId, "createError", createErr)
		capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy)
		return adoptProtectionPolicyIdentity(r.Client, rctx, *adopted.ExtId)
	}

	if converged.IsUnauthenticated(createErr) || converged.IsUnauthorized(createErr) {
		err := fmt.Errorf("failed to create protection policy %s: %w", ppName, createErr)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, err, false)
		return nil, err
	}
	if converged.IsNotFound(createErr) {
		return nil, r.recoverStickyFailedProtectionPolicyCreate(rctx, createErr)
	}

	switch services.ClassifyError(createErr) {
	case services.ClassTerminal:
		return nil, r.failTerminalProtectionPolicyCreate(rctx, createErr)
	case services.ClassAccepted:
		err := fmt.Errorf("failed to create protection policy %s: %w", ppName, createErr)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, err, false)
		return nil, err
	}

	if isPrismTaskFailed(createErr) {
		return nil, r.recoverStickyFailedProtectionPolicyCreate(rctx, createErr)
	}

	// Keep the request-id so a later reconcile replays the same Prism create.
	err := fmt.Errorf("failed to create protection policy %s: %w", ppName, createErr)
	capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, err, false)
	return nil, err
}

// protectionPolicyCreateFailureCount returns the persisted count of confirmed
// protection-policy Create failures.
func protectionPolicyCreateFailureCount(vha *infrav1.NutanixVirtualHADomain) int {
	return annotationFailureCount(vha.Annotations, ProtectionPolicyCreateFailureCountAnnotation)
}

// terminalProtectionPolicyCreateError wraps err as terminal and tells the operator
// how to retry once the root cause is fixed: the failure budget is only reset by a
// successful adopt/create, so it must be cleared by hand.
func terminalProtectionPolicyCreateError(err error) *terminalReconcileError {
	return &terminalReconcileError{
		err: fmt.Errorf("%w; after fixing the cause, remove the %s annotation from the NutanixVirtualHADomain to retry",
			err, ProtectionPolicyCreateFailureCountAnnotation),
	}
}

// failTerminalProtectionPolicyCreate clears the sticky request-id and records a
// terminal create failure so reconcile does not replay the same FAILED Prism task.
func (r *NutanixVirtualHADomainReconciler) failTerminalProtectionPolicyCreate(
	rctx *nctx.VHADomainContext,
	createErr error,
) error {
	err := fmt.Errorf("prism protection policy create failed with a non-retryable error; not retrying: %w", createErr)
	capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, err, true)
	return r.failProtectionPolicyCreate(rctx, maxFailedProtectionPolicyCreateAttempts, err)
}

// failProtectionPolicyCreate pins the failure count, clears the request-id and
// retry-after, and surfaces err on the PCResourcesValidated condition.
func (r *NutanixVirtualHADomainReconciler) failProtectionPolicyCreate(
	rctx *nctx.VHADomainContext,
	failureCount int,
	err error,
) error {
	log := ctrl.LoggerFrom(rctx.Context)
	if persistErr := persistFailedProtectionPolicyCreateBackoff(r.Client, rctx, nil, failureCount); persistErr != nil {
		return fmt.Errorf("failed to persist terminal protection policy create failure: %w (%v)", persistErr, err)
	}
	terminalErr := terminalProtectionPolicyCreateError(err)
	conditions.Set(rctx.VHADomain, metav1.Condition{
		Type:    infrav1.VHADomainPCResourcesValidatedCondition,
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.VHADomainProtectionPolicyCreateFailedReason,
		Message: terminalErr.Error(),
	})
	log.Info("Protection policy create is terminal; cleared request-id and stopped retries",
		"attempts", failureCount,
		"failureReason", infrav1.VHADomainProtectionPolicyCreateFailedReason,
		"resetAnnotation", ProtectionPolicyCreateFailureCountAnnotation)
	return terminalErr
}

// recoverStickyFailedProtectionPolicyCreate arms durable create backoff after a
// confirmed Prism task failure when no policy was adopted. The sticky request-id
// is cleared so the next attempt (after backoff) mints a fresh idempotency key
// instead of replaying the same FAILED task.
func (r *NutanixVirtualHADomainReconciler) recoverStickyFailedProtectionPolicyCreate(
	rctx *nctx.VHADomainContext,
	createErr error,
) error {
	log := ctrl.LoggerFrom(rctx.Context)
	failureCount := protectionPolicyCreateFailureCount(rctx.VHADomain) + 1
	if failureCount >= maxFailedProtectionPolicyCreateAttempts {
		err := fmt.Errorf("prism protection policy create failed %d times; not retrying: %w", failureCount, createErr)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, err, true)
		return r.failProtectionPolicyCreate(rctx, failureCount, err)
	}

	retryAt := nowFunc().Add(failedProtectionPolicyCreateRetryAfter)
	if persistErr := persistFailedProtectionPolicyCreateBackoff(r.Client, rctx, &retryAt, failureCount); persistErr != nil {
		return fmt.Errorf("failed to persist protection policy create backoff: %w (create error: %v)", persistErr, createErr)
	}
	msg := fmt.Sprintf("Prism protection policy create failed (attempt %d/%d); will retry after %s: %v",
		failureCount, maxFailedProtectionPolicyCreateAttempts, failedProtectionPolicyCreateRetryAfter, createErr)
	conditions.Set(rctx.VHADomain, metav1.Condition{
		Type:    infrav1.VHADomainPCResourcesValidatedCondition,
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.VHADomainProtectionPolicyCreateFailedReason,
		Message: msg,
	})
	log.Info("Armed protection policy create backoff after Prism create task failure; will retry with a new idempotency key",
		"attempt", failureCount,
		"maxAttempts", maxFailedProtectionPolicyCreateAttempts,
		"retryAfter", failedProtectionPolicyCreateRetryAfter.String(),
		"retryAt", retryAt.UTC().Format(time.RFC3339))
	capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, createErr, false)
	return &delayedReconcileError{after: failedProtectionPolicyCreateRetryAfter, err: createErr}
}

// getOrCreateVHADomainRecoveryPlan creates or retrieves the recovery plan whose
// primary location is the prism element at primaryIndex (the other PE is the
// recovery location). The recovery plan is created via the v3 API with the full
// network mapping / witness / availability-zone configuration. The returned
// identifier is resolved to a UUID.
func (r *NutanixVirtualHADomainReconciler) getOrCreateVHADomainRecoveryPlan(
	rctx *nctx.VHADomainContext,
	group string,
	peUUIDs []string,
	peNames []string,
	subnetNames [][]string,
	primaryIndex int,
	azURL string,
) (*infrav1.NutanixResourceIdentifier, error) {
	log := ctrl.LoggerFrom(rctx.Context)

	if len(peUUIDs) != 2 || len(peNames) != 2 {
		err := fmt.Errorf("expected exactly 2 prism elements for the metro to create recovery plan, got %d", len(peUUIDs))
		noteVHA(capxmetrics.OpRecoveryPlan, err)
		return nil, err
	}

	rpName := vhaRecoveryPlanName(rctx.VHADomain.Name, group, primaryIndex)

	existing, err := services.FindRecoveryPlanByName(rctx.Context, rctx.NutanixClient.V3, rpName)
	if err != nil {
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, err, false)
		return nil, err
	}
	if existing != nil && existing.Metadata != nil && existing.Metadata.UUID != "" {
		log.Info("Recovery plan already exists", "name", rpName, "uuid", existing.Metadata.UUID)
		capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan)
		return &infrav1.NutanixResourceIdentifier{
			Type: infrav1.NutanixIdentifierUUID,
			UUID: ptr.To(existing.Metadata.UUID),
		}, nil
	}

	categoryVal, err := vhaCategoryValue(rctx.VHADomain.Name, group, primaryIndex)
	if err != nil {
		noteVHA(capxmetrics.OpRecoveryPlan, err)
		return nil, err
	}

	rpInput := services.BuildVHARecoveryPlanIntentInput(
		rpName,
		fmt.Sprintf("CAPX vHA domain recovery plan for %s movement group %q (primary: index %d)", rctx.VHADomain.Name, group, primaryIndex),
		VHADomainDefaultCategoryKey,
		categoryVal,
		azURL,
		peUUIDs,
		peNames,
		subnetNames,
		primaryIndex,
	)

	resp, err := rctx.NutanixClient.V3.CreateRecoveryPlan(rctx.Context, rpInput)
	if err != nil {
		createErr := fmt.Errorf("failed to create recovery plan %s: %w", rpName, err)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, createErr, false)
		return nil, createErr
	}
	if resp == nil || resp.Metadata == nil || resp.Metadata.UUID == "" {
		createErr := fmt.Errorf("recovery plan %s created but response missing UUID", rpName)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, createErr, false)
		return nil, createErr
	}

	rpUUID := resp.Metadata.UUID
	log.Info("Created recovery plan, waiting for task to complete", "name", rpName, "uuid", rpUUID)

	if resp.Status == nil || resp.Status.ExecutionContext == nil || resp.Status.ExecutionContext.TaskUUID == nil {
		createErr := fmt.Errorf("recovery plan %s created but response missing task UUID", rpName)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, createErr, false)
		return nil, createErr
	}

	taskUUID, ok := resp.Status.ExecutionContext.TaskUUID.(string)
	if !ok {
		createErr := fmt.Errorf("recovery plan %s: task UUID is not a string", rpName)
		capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, createErr, false)
		return nil, createErr
	}
	log.Info("Waiting for recovery plan creation task", "name", rpName, "taskUUID", taskUUID)
	// v3 Wait does not return the Prism task struct, so duration is wall clock.
	waitStarted := time.Now()
	if err := nutanixclient.WaitForTaskToSucceed(rctx.Context, rctx.NutanixClient, taskUUID); err != nil {
		err = enrichTaskErrorWithFailedSubtasks(rctx.Context, rctx.ConvergedClient, taskUUID, err)
		taskErr := fmt.Errorf("recovery plan %s creation task failed: %w", rpName, err)
		recordV3TaskWait(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, time.Since(waitStarted), taskErr)
		return nil, taskErr
	}
	recordV3TaskWait(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, time.Since(waitStarted), nil)
	capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan)

	log.Info("Recovery plan created successfully", "name", rpName, "uuid", rpUUID)
	return &infrav1.NutanixResourceIdentifier{
		Type: infrav1.NutanixIdentifierUUID,
		UUID: ptr.To(rpUUID),
	}, nil
}

// deleteVHADomainPCResources cleans up all PC resources referenced by the vHA
// domain. Deletion order: recovery plans -> protection policy -> categories.
func (r *NutanixVirtualHADomainReconciler) deleteVHADomainPCResources(rctx *nctx.VHADomainContext) error {
	log := ctrl.LoggerFrom(rctx.Context)

	if err := r.deleteVHADomainRecoveryPlans(rctx); err != nil {
		return err
	}
	if err := r.deleteVHADomainProtectionPolicy(rctx); err != nil {
		return err
	}
	if err := r.deleteVHADomainCategories(rctx); err != nil {
		return err
	}

	log.Info("Successfully cleaned up vHADomain PC resources")
	return nil
}

// deleteVHADomainRecoveryPlans deletes every recovery plan referenced by the vHA
// domain's movement groups, tolerating plans that are already gone.
func (r *NutanixVirtualHADomainReconciler) deleteVHADomainRecoveryPlans(rctx *nctx.VHADomainContext) error {
	log := ctrl.LoggerFrom(rctx.Context)

	for _, movementGroup := range rctx.VHADomain.Spec.MovementGroups {
		groupName := movementGroup.Name
		for i := range movementGroup.CategoryRecoveryPlans {
			rp := movementGroup.CategoryRecoveryPlans[i].RecoveryPlan
			rpUUID := rp.String()
			if rpUUID == "" {
				continue
			}
			log.Info("Deleting recovery plan", "movementGroup", groupName, "identifier", rp.DisplayString())
			resp, err := rctx.NutanixClient.V3.DeleteRecoveryPlan(rctx.Context, rpUUID)
			if err != nil {
				if !strings.Contains(fmt.Sprint(err), "ENTITY_NOT_FOUND") {
					deleteErr := fmt.Errorf("failed to delete recovery plan %s: %w", rp.DisplayString(), err)
					capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, deleteErr, false)
					return deleteErr
				}
				log.V(1).Info("Recovery plan already deleted", "identifier", rp.DisplayString())
				capxmetrics.Default().RecordIdempotent(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, capxmetrics.ReasonAlreadyAbsent)
				continue
			}

			// Wait for the deletion task to complete before proceeding. Recovery plan
			// deletion is asynchronous and, until it finishes, the plan still references
			// the vHA categories. Deleting those categories next (deleteVHADomainCategories)
			// would otherwise race the in-flight deletion and fail with the category still
			// in use, which is then silently swallowed and leaks the category in Prism Central.
			if resp != nil && resp.Status != nil && resp.Status.ExecutionContext != nil && resp.Status.ExecutionContext.TaskUUID != nil {
				taskUUID, ok := resp.Status.ExecutionContext.TaskUUID.(string)
				if ok && taskUUID != "" {
					log.V(1).Info("Waiting for recovery plan deletion task", "identifier", rp.DisplayString(), "taskUUID", taskUUID)
					waitStarted := time.Now()
					if err := nutanixclient.WaitForTaskToSucceed(rctx.Context, rctx.NutanixClient, taskUUID); err != nil {
						deleteErr := fmt.Errorf("recovery plan %s deletion task failed: %w", rp.DisplayString(), err)
						recordV3TaskWait(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, time.Since(waitStarted), deleteErr)
						return deleteErr
					}
					recordV3TaskWait(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, time.Since(waitStarted), nil)
				}
			}
			capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan)
		}
	}
	return nil
}

// deleteVHADomainProtectionPolicy deletes the vHA domain's protection policy,
// tolerating a policy that is already gone. When Spec has no UUID, it falls back
// to the CAPX-managed name: request-id is persisted before Create, so Prism can
// already own k8s-vha-capx-<name> while Spec.ProtectionPolicy is still empty.
func (r *NutanixVirtualHADomainReconciler) deleteVHADomainProtectionPolicy(rctx *nctx.VHADomainContext) error {
	log := ctrl.LoggerFrom(rctx.Context)
	ppName := vhaProtectionPolicyName(rctx.VHADomain.Name)

	ppUUID, err := r.resolveProtectionPolicyUUIDForDelete(rctx, ppName)
	if err != nil {
		return err
	}
	if ppUUID == "" {
		log.V(1).Info("No protection policy to delete", "name", ppName)
		return nil
	}

	log.Info("Deleting protection policy", "name", ppName, "uuid", ppUUID)
	if err := rctx.ConvergedClient.DataPolicies.ProtectionPolicies.Delete(rctx.Context, ppUUID); err != nil {
		if !converged.IsNotFound(err) {
			deleteErr := fmt.Errorf("failed to delete protection policy %s (uuid=%s): %w", ppName, ppUUID, err)
			capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, deleteErr, false)
			return deleteErr
		}
		log.V(1).Info("Protection policy already deleted", "name", ppName, "uuid", ppUUID)
		capxmetrics.Default().RecordIdempotent(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, capxmetrics.ReasonAlreadyAbsent)
		return nil
	}
	capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy)
	return nil
}

// resolveProtectionPolicyUUIDForDelete returns the Prism UUID to delete. Spec UUID
// wins when present; otherwise the CAPX-managed name is looked up so teardown still
// cleans up a policy created after the request-id was persisted but before Spec was
// adopted.
func (r *NutanixVirtualHADomainReconciler) resolveProtectionPolicyUUIDForDelete(
	rctx *nctx.VHADomainContext,
	ppName string,
) (string, error) {
	log := ctrl.LoggerFrom(rctx.Context)
	if pp := rctx.VHADomain.Spec.ProtectionPolicy; pp != nil && pp.IsUUID() {
		return *pp.UUID, nil
	}

	found, err := services.FindProtectionPolicyByName(rctx.Context, rctx.ConvergedClient, ppName)
	if err != nil {
		return "", fmt.Errorf("failed to find protection policy %s for deletion: %w", ppName, err)
	}
	if found == nil || found.ExtId == nil {
		return "", nil
	}
	log.Info("Resolved protection policy for deletion by CAPX name", "name", ppName, "uuid", *found.ExtId)
	return *found.ExtId, nil
}

// deleteVHADomainCategories deletes the de-duplicated set of categories
// referenced by the vHA domain's movement groups.
func (r *NutanixVirtualHADomainReconciler) deleteVHADomainCategories(rctx *nctx.VHADomainContext) error {
	log := ctrl.LoggerFrom(rctx.Context)

	categoryIdentifiers := make([]*infrav1.NutanixCategoryIdentifier, 0)
	seen := make(map[string]struct{})
	for _, movementGroup := range rctx.VHADomain.Spec.MovementGroups {
		for i := range movementGroup.CategoryRecoveryPlans {
			category := movementGroup.CategoryRecoveryPlans[i].Category
			key := category.Key + "/" + category.Value
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			categoryIdentifiers = append(categoryIdentifiers, &infrav1.NutanixCategoryIdentifier{
				Key:   category.Key,
				Value: category.Value,
			})
		}
	}
	if len(categoryIdentifiers) > 0 {
		log.Info("Deleting vHA domain categories", "count", len(categoryIdentifiers))
		if err := deleteCategoryKeyValues(rctx.Context, rctx.ConvergedClient, categoryIdentifiers); err != nil {
			err = fmt.Errorf("failed to delete vHA domain categories: %w", err)
			noteVHA(capxmetrics.OpCategory, err)
			return err
		}
	}
	return nil
}

func noteVHA(operation string, err error) {
	if err == nil {
		return
	}
	capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, operation, err, false)
}
