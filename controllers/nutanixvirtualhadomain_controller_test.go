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
	"testing"
	"time"

	"github.com/google/uuid"
	dpModels "github.com/nutanix/ntnx-api-golang-clients/datapolicies-go-client/v4/models/datapolicies/v4/config"
	prismModels "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	mocknutanixv3 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/mocks/nutanix"
	nctx "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/context"
	"github.com/nutanix-cloud-native/prism-go-client/converged"
	v4Converged "github.com/nutanix-cloud-native/prism-go-client/converged/v4"
	prismclientv3 "github.com/nutanix-cloud-native/prism-go-client/v3"
	v3models "github.com/nutanix-cloud-native/prism-go-client/v3/models"
)

const (
	vhaNamespace   = "default"
	vhaClusterName = "test-cluster"
	vhaNtnxCluster = "test-ntnxcluster"
)

func newVHAScheme(g *WithT) *runtime.Scheme {
	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	g.Expect(capiv1beta2.AddToScheme(scheme)).To(Succeed())
	return scheme
}

func newVHAReconciler(g *WithT, objs ...client.Object) *NutanixVirtualHADomainReconciler {
	scheme := newVHAScheme(g)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return &NutanixVirtualHADomainReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}
}

// vhaDomainObj builds a NutanixVirtualHADomain carrying the cluster-name label and the finalizer.
func vhaDomainObj(name, clusterName string) *infrav1.NutanixVirtualHADomain {
	return &infrav1.NutanixVirtualHADomain{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  vhaNamespace,
			Labels:     map[string]string{capiv1beta2.ClusterNameLabel: clusterName},
			Finalizers: []string{infrav1.NutanixVirtualHADomainFinalizer},
		},
		Spec: infrav1.NutanixVirtualHADomainSpec{
			MetroRef: corev1.LocalObjectReference{Name: "metro-test"},
		},
	}
}

func TestVHADomainNameHelpers(t *testing.T) {
	g := NewWithT(t)

	cat0, err := vhaCategoryValue("d1", "default", 0)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cat0).To(Equal("k8s-vha-capx-d1-default-0"))
	cat1, err := vhaCategoryValue("d1", "default", 1)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cat1).To(Equal("k8s-vha-capx-d1-default-1"))
	g.Expect(vhaRecoveryPlanName("d1", "default", 0)).To(Equal("k8s-vha-capx-d1-default-0"))
	g.Expect(vhaProtectionPolicyName("d1")).To(Equal("k8s-vha-capx-d1"))

	longDomain := vHADomainName("nkp-management-cluster-rocky", "production-metro")
	_, err = vhaCategoryValue(longDomain, vhaDefaultMovementGroup, 0)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("Prism Central limits category values to 64"))
}

// TestVHADomainDefaultCategoryKey_Contract guards the implicit contract shared with CSI and NKP for
// k8s-HA: the vHADomain category key MUST be exactly "k8s-vha-native-site". CSI/NKP rely on this
// literal, so changing the constant silently would break k8s-HA in the field. This test fails loudly
// so whoever changes the constant is alerted to the downstream contract.
func TestVHADomainDefaultCategoryKey_Contract(t *testing.T) {
	assert.Equal(t, "k8s-vha-native-site", VHADomainDefaultCategoryKey,
		"the vHADomain category key is an implicit contract with CSI/NKP for k8s-HA and must not change")
}

// TestGetOrCreateVHADomainGroupCategories_UsesContractKey ensures every category generated for a
// vHADomain is created with the contract key "k8s-vha-native-site". This upholds the CSI/NKP k8s-HA
// contract at category-creation time (part of the "category is always created with the key
// k8s-vha-native-site" requirement).
func TestGetOrCreateVHADomainGroupCategories_UsesContractKey(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx := context.Background()
	mockClient := NewMockConvergedClient(ctrl)

	// Two failure domains -> two categories are generated, each with a distinct value but the same
	// contract key. Every category is looked up (List) and, when missing, created (Create).
	mockClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Category{}, nil).Times(2)
	mockClient.MockCategories.EXPECT().Create(ctx, gomock.Any()).DoAndReturn(
		func(_ context.Context, in *prismModels.Category) (*prismModels.Category, error) {
			// The core contract assertion: the key is always "k8s-vha-native-site".
			assert.Equal(t, "k8s-vha-native-site", *in.Key)
			in.ExtId = ptr.To("ext-" + *in.Value)
			return in, nil
		},
	).Times(2)

	r := &NutanixVirtualHADomainReconciler{}
	rctx := &nctx.VHADomainContext{
		Context:         ctx,
		ConvergedClient: mockClient.Client,
		VHADomain:       vhaDomainObj("d1", vhaClusterName),
	}

	failureDomains := []*infrav1.NutanixFailureDomain{
		{ObjectMeta: metav1.ObjectMeta{Name: "fd-0", Namespace: vhaNamespace}},
		{ObjectMeta: metav1.ObjectMeta{Name: "fd-1", Namespace: vhaNamespace}},
	}

	categories, err := r.getOrCreateVHADomainGroupCategories(rctx, vhaDefaultMovementGroup, failureDomains)
	require.NoError(t, err)
	require.Len(t, categories, len(failureDomains))

	// One and only one value is generated per failure domain, and the key is the contract key for all.
	seenValues := map[string]struct{}{}
	for _, c := range categories {
		assert.Equal(t, VHADomainDefaultCategoryKey, c.Key)
		_, dup := seenValues[c.Value]
		assert.False(t, dup, "each failure domain must map to a distinct category value")
		seenValues[c.Value] = struct{}{}
	}
	assert.Len(t, seenValues, len(failureDomains))
}

func TestVHADomainReconcileDelete_BlockedWhenOwnerNotInDeletion(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	cluster := &capiv1beta2.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: vhaClusterName, Namespace: vhaNamespace},
		Spec: capiv1beta2.ClusterSpec{
			InfrastructureRef: capiv1beta2.ContractVersionedObjectReference{Name: vhaNtnxCluster},
		},
	}
	ntnxCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{Name: vhaNtnxCluster, Namespace: vhaNamespace},
	}
	vHADomain := vhaDomainObj("d1", vhaClusterName)

	r := newVHAReconciler(g)
	rctx := &nctx.VHADomainContext{
		Context:        ctx,
		Cluster:        cluster,
		NutanixCluster: ntnxCluster,
		VHADomain:      vHADomain,
	}

	err := r.reconcileDelete(rctx)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("is not in deletion"))

	cond := conditions.Get(vHADomain, infrav1.VHADomainSafeForDeletionCondition)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(infrav1.VHADomainOwnerNotInDeletion))

	// The finalizer must be retained so deletion stays blocked.
	g.Expect(ctrlutil.ContainsFinalizer(vHADomain, infrav1.NutanixVirtualHADomainFinalizer)).To(BeTrue())
}

func TestVHADomainReconcileDelete_AllowedWhenOwnersInDeletion(t *testing.T) {
	g := NewWithT(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	ctx := context.Background()

	// Both the owning Cluster and NutanixCluster are themselves in deletion, so the
	// vHADomain is safe to clean up. Spec has no ProtectionPolicy UUID, so delete
	// falls back to a CAPX-name lookup; with no match there is nothing to remove
	// and the finalizer must be dropped.
	now := metav1.Now()
	cluster := &capiv1beta2.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              vhaClusterName,
			Namespace:         vhaNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"test/keep"},
		},
		Spec: capiv1beta2.ClusterSpec{
			InfrastructureRef: capiv1beta2.ContractVersionedObjectReference{Name: vhaNtnxCluster},
		},
	}
	ntnxCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              vhaNtnxCluster,
			Namespace:         vhaNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"test/keep"},
		},
	}
	vHADomain := vhaDomainObj("d1", vhaClusterName)
	mockClient := NewMockConvergedClient(ctrl)
	mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)

	r := newVHAReconciler(g)
	rctx := &nctx.VHADomainContext{
		Context:         ctx,
		Cluster:         cluster,
		NutanixCluster:  ntnxCluster,
		VHADomain:       vHADomain,
		ConvergedClient: mockClient.Client,
	}

	err := r.reconcileDelete(rctx)
	g.Expect(err).NotTo(HaveOccurred())

	cond := conditions.Get(vHADomain, infrav1.VHADomainSafeForDeletionCondition)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(infrav1.VHADomainCleanupSucceeded))

	g.Expect(ctrlutil.ContainsFinalizer(vHADomain, infrav1.NutanixVirtualHADomainFinalizer)).To(BeFalse())
}

func TestVHADomainReconcileDelete_BlockedWhenOnlyNutanixClusterLive(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	// The owning Cluster is already in deletion but the NutanixCluster is not, so the
	// vHADomain deletion must still be blocked and the blocking message must call out
	// the NutanixCluster.
	now := metav1.Now()
	cluster := &capiv1beta2.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              vhaClusterName,
			Namespace:         vhaNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"test/keep"},
		},
	}
	ntnxCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{Name: vhaNtnxCluster, Namespace: vhaNamespace},
	}
	vHADomain := vhaDomainObj("d1", vhaClusterName)

	r := newVHAReconciler(g)
	rctx := &nctx.VHADomainContext{
		Context:        ctx,
		Cluster:        cluster,
		NutanixCluster: ntnxCluster,
		VHADomain:      vHADomain,
	}

	err := r.reconcileDelete(rctx)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring(vhaNtnxCluster))
	g.Expect(err.Error()).To(ContainSubstring("is not in deletion"))
	g.Expect(ctrlutil.ContainsFinalizer(vHADomain, infrav1.NutanixVirtualHADomainFinalizer)).To(BeTrue())
}

func TestVHADomainReconcile_NotFound(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	r := newVHAReconciler(g)
	res, err := r.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKey{Name: "does-not-exist", Namespace: vhaNamespace},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(reconcile.Result{}))
}

func TestVHADomainReconcile_MissingCluster(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	// The vHADomain references a Cluster via its label, but that Cluster does not
	// exist, so Reconcile must surface the lookup error instead of proceeding.
	vHADomain := vhaDomainObj("d1", "missing-cluster")

	r := newVHAReconciler(g, vHADomain)
	_, err := r.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKey{Name: vHADomain.Name, Namespace: vHADomain.Namespace},
	})
	g.Expect(err).To(HaveOccurred())
}

func TestVHADomainReconcile_PausedVHADomain(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	// Reconcile should short-circuit when the vHADomain itself is paused, without requiring the
	// NutanixCluster to exist.
	vHADomain := vhaDomainObj("d1", vhaClusterName)
	vHADomain.Annotations = map[string]string{capiv1beta2.PausedAnnotation: "true"}
	cluster := &capiv1beta2.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: vhaClusterName, Namespace: vhaNamespace},
		Spec: capiv1beta2.ClusterSpec{
			InfrastructureRef: capiv1beta2.ContractVersionedObjectReference{Name: vhaNtnxCluster},
		},
	}

	r := newVHAReconciler(g, vHADomain, cluster)
	res, err := r.Reconcile(ctx, reconcile.Request{
		NamespacedName: client.ObjectKey{Name: vHADomain.Name, Namespace: vHADomain.Namespace},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(reconcile.Result{}))
}

func TestVHADomainReconcileNormal_AddsFinalizer(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	// A vHADomain without the finalizer must get it added and reconcileNormal must
	// return early (before any Prism Central work) so the finalizer is persisted first.
	vHADomain := vhaDomainObj("d1", vhaClusterName)
	vHADomain.Finalizers = nil

	r := newVHAReconciler(g)
	rctx := &nctx.VHADomainContext{Context: ctx, VHADomain: vHADomain}

	err := r.reconcileNormal(rctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ctrlutil.ContainsFinalizer(vHADomain, infrav1.NutanixVirtualHADomainFinalizer)).To(BeTrue())
}

func TestVHADomainReconcileNormal_MetroNotFound(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	// With the finalizer already present, reconcileNormal proceeds to resolve the
	// referenced NutanixMetro. When it is absent the reconcile fails and readiness
	// must be cleared.
	vHADomain := vhaDomainObj("d1", vhaClusterName)
	vHADomain.Status.Ready = true

	r := newVHAReconciler(g)
	rctx := &nctx.VHADomainContext{Context: ctx, VHADomain: vHADomain}

	err := r.reconcileNormal(rctx)
	g.Expect(err).To(HaveOccurred())
	g.Expect(vHADomain.Status.Ready).To(BeFalse())
}

func TestVHADomainEnsurePCResources_RequiresTwoFailureDomains(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	vHADomain := vhaDomainObj("d1", vhaClusterName)
	r := newVHAReconciler(g)
	rctx := &nctx.VHADomainContext{Context: ctx, VHADomain: vHADomain}

	fds := []*infrav1.NutanixFailureDomain{
		{ObjectMeta: metav1.ObjectMeta{Name: "fd-1", Namespace: vhaNamespace}},
	}
	err := r.ensureVHADomainPCResources(rctx, fds)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("exactly 2 failure domains"))
}

func TestGetOrMintProtectionPolicyCreationRequestID(t *testing.T) {
	t.Run("mints and durably persists a new request ID", func(t *testing.T) {
		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vha.DeepCopy()).Build()

		rctx := &nctx.VHADomainContext{Context: ctx, VHADomain: vha}

		requestID, err := getOrMintProtectionPolicyCreationRequestID(fakeClient, rctx)
		require.NoError(t, err)
		_, err = uuid.Parse(requestID)
		require.NoError(t, err)
		assert.Equal(t, requestID, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])

		persisted := &infrav1.NutanixVirtualHADomain{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(vha), persisted))
		assert.Equal(t, requestID, persisted.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
	})

	t.Run("reuses a previously persisted request ID", func(t *testing.T) {
		ctx := context.Background()
		existing := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{ProtectionPolicyCreationRequestIDAnnotation: existing}

		rctx := &nctx.VHADomainContext{Context: ctx, VHADomain: vha}

		requestID, err := getOrMintProtectionPolicyCreationRequestID(nil, rctx)
		require.NoError(t, err)
		assert.Equal(t, existing, requestID)
	})
}

func TestGetOrCreateVHADomainProtectionPolicy(t *testing.T) {
	const (
		ppUUID   = "pp-uuid-1"
		peUUID0  = "pe-uuid-0"
		peUUID1  = "pe-uuid-1"
		pcExtID  = "pc-ext-id"
		catExtID = "cat-ext-id"
	)

	categories := []infrav1.NutanixCategoryIdentifier{
		{Key: VHADomainDefaultCategoryKey, Value: "k8s-vha-capx-d1-default-0"},
		{Key: VHADomainDefaultCategoryKey, Value: "k8s-vha-capx-d1-default-1"},
	}
	peUUIDs := []string{peUUID0, peUUID1}
	ppName := vhaProtectionPolicyName("d1")

	expectCategoryLookups := func(mockClient *MockConvergedClientWrapper, ctx context.Context) {
		mockClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Category{{
			ExtId: ptr.To(catExtID),
			Key:   ptr.To(VHADomainDefaultCategoryKey),
			Value: ptr.To("k8s-vha-capx-d1-default-0"),
		}}, nil)
		mockClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Category{{
			ExtId: ptr.To(catExtID + "-1"),
			Key:   ptr.To(VHADomainDefaultCategoryKey),
			Value: ptr.To("k8s-vha-capx-d1-default-1"),
		}}, nil)
	}

	expectDomainManager := func(mockClient *MockConvergedClientWrapper, ctx context.Context) {
		mockClient.MockDomainManager.EXPECT().List(ctx).Return([]prismModels.DomainManager{{
			ExtId: ptr.To(pcExtID),
		}}, nil)
	}

	newFakeReconciler := func(t *testing.T, vha *infrav1.NutanixVirtualHADomain) *NutanixVirtualHADomainReconciler {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vha.DeepCopy()).Build()
		return &NutanixVirtualHADomainReconciler{Client: fakeClient, Scheme: scheme}
	}

	t.Run("Spec UUID present hits Get and skips Create", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Spec.ProtectionPolicy = &infrav1.NutanixResourceIdentifier{
			Type: infrav1.NutanixIdentifierUUID,
			UUID: ptr.To(ppUUID),
		}
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation:  "leftover-request-id",
			ProtectionPolicyCreateFailureCountAnnotation: "2",
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().Get(ctx, ppUUID).Return(&dpModels.ProtectionPolicy{
			ExtId: ptr.To(ppUUID),
			Name:  ptr.To(ppName),
		}, nil)

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.True(t, got.IsUUID())
		assert.Equal(t, ppUUID, *got.UUID)
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreateFailureCountAnnotation])
	})

	t.Run("Spec UUID Get with non-CAPX name falls back to Create for generated name", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		foreignUUID := "foreign-pp-uuid"
		mintedRequestID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		createdUUID := "capx-pp-uuid"
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Spec.ProtectionPolicy = &infrav1.NutanixResourceIdentifier{
			Type: infrav1.NutanixIdentifierUUID,
			UUID: ptr.To(foreignUUID),
		}
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation:  mintedRequestID,
			ProtectionPolicyCreateFailureCountAnnotation: "1",
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().Get(ctx, foreignUUID).Return(&dpModels.ProtectionPolicy{
			ExtId: ptr.To(foreignUUID),
			Name:  ptr.To("some-other-policy"),
		}, nil)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		mockClient.MockProtectionPolicies.EXPECT().
			Create(v4Converged.WithRequestID(ctx, mintedRequestID), gomock.Any()).
			DoAndReturn(func(_ context.Context, in *dpModels.ProtectionPolicy) (*dpModels.ProtectionPolicy, error) {
				assert.Equal(t, ppName, *in.Name)
				in.ExtId = ptr.To(createdUUID)
				return in, nil
			})

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, createdUUID, *got.UUID)
		assert.Equal(t, createdUUID, *vha.Spec.ProtectionPolicy.UUID)
		// Mismatch must not clear create annotations before Create; adopt clears them after success.
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreateFailureCountAnnotation])
	})

	t.Run("Spec UUID 404 falls back to name adopt without Create", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Spec.ProtectionPolicy = &infrav1.NutanixResourceIdentifier{
			Type: infrav1.NutanixIdentifierUUID,
			UUID: ptr.To("stale-uuid"),
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().Get(ctx, "stale-uuid").Return(
			nil, &converged.APIError{Kind: converged.ErrNotFound, Message: "not found"})
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{{
			ExtId: ptr.To(ppUUID),
			Name:  ptr.To(ppName),
		}}, nil)

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, ppUUID, *got.UUID)
		assert.Equal(t, ppUUID, *vha.Spec.ProtectionPolicy.UUID)

		persisted := &infrav1.NutanixVirtualHADomain{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(vha), persisted))
		require.NotNil(t, persisted.Spec.ProtectionPolicy)
		assert.Equal(t, ppUUID, *persisted.Spec.ProtectionPolicy.UUID)
	})

	t.Run("name miss creates with request-id and records Spec UUID", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		mintedRequestID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation: mintedRequestID,
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)

		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		mockClient.MockProtectionPolicies.EXPECT().
			Create(v4Converged.WithRequestID(ctx, mintedRequestID), gomock.Any()).
			DoAndReturn(func(_ context.Context, in *dpModels.ProtectionPolicy) (*dpModels.ProtectionPolicy, error) {
				assert.Equal(t, ppName, *in.Name)
				in.ExtId = ptr.To(ppUUID)
				return in, nil
			})

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, ppUUID, *got.UUID)
		assert.Equal(t, ppUUID, *vha.Spec.ProtectionPolicy.UUID)
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])

		persisted := &infrav1.NutanixVirtualHADomain{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(vha), persisted))
		require.NotNil(t, persisted.Spec.ProtectionPolicy)
		assert.Equal(t, ppUUID, *persisted.Spec.ProtectionPolicy.UUID)
		assert.Empty(t, persisted.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
	})

	t.Run("Create fails but name find adopts", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)

		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		mockClient.MockProtectionPolicies.EXPECT().Create(ctxWithRequestID(), gomock.Any()).Return(
			nil, errors.New("create conflict"))
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{{
			ExtId: ptr.To(ppUUID),
			Name:  ptr.To(ppName),
		}}, nil)

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, ppUUID, *got.UUID)
		assert.Equal(t, ppUUID, *vha.Spec.ProtectionPolicy.UUID)
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
	})

	t.Run("Create fails and name miss keeps request-id", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		existingRequestID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation: existingRequestID,
		}
		r := newFakeReconciler(t, vha)

		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil).Times(2)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		mockClient.MockProtectionPolicies.EXPECT().
			Create(v4Converged.WithRequestID(ctx, existingRequestID), gomock.Any()).
			Return(nil, errors.New("temporary create failure"))

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Equal(t, existingRequestID, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
		assert.Contains(t, err.Error(), "failed to create protection policy")

		persisted := &infrav1.NutanixVirtualHADomain{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(vha), persisted))
		assert.Equal(t, existingRequestID, persisted.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
	})

	t.Run("Prism task failure arms sticky backoff and clears request-id", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		existingRequestID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation: existingRequestID,
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil).Times(2)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		taskErr := fmt.Errorf("failed to create protection policy: %w",
			fmt.Errorf("task %s failed: boom", "task-1"))
		mockClient.MockProtectionPolicies.EXPECT().
			Create(v4Converged.WithRequestID(ctx, existingRequestID), gomock.Any()).
			Return(nil, taskErr)

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
		assert.Equal(t, "1", vha.Annotations[ProtectionPolicyCreateFailureCountAnnotation])
		assert.NotEmpty(t, vha.Annotations[ProtectionPolicyCreateRetryAfterAnnotation])
		after, ok := requeueAfterFromError(err)
		assert.True(t, ok)
		assert.Equal(t, failedProtectionPolicyCreateRetryAfter, after)
	})

	t.Run("terminal Create failure clears request-id and returns terminalReconcileError", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		existingRequestID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation: existingRequestID,
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil).Times(2)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		termErr := &converged.APIError{StatusCode: 400, Message: "bad request"}
		mockClient.MockProtectionPolicies.EXPECT().
			Create(v4Converged.WithRequestID(ctx, existingRequestID), gomock.Any()).
			Return(nil, termErr)

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.True(t, isTerminalReconcileError(err))
		assert.Contains(t, err.Error(), ProtectionPolicyCreateFailureCountAnnotation)
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
		assert.Equal(t, "4", vha.Annotations[ProtectionPolicyCreateFailureCountAnnotation])
		cond := conditions.Get(vha, infrav1.VHADomainPCResourcesValidatedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, infrav1.VHADomainProtectionPolicyCreateFailedReason, cond.Reason)
		assert.Contains(t, cond.Message, ProtectionPolicyCreateFailureCountAnnotation)
	})

	t.Run("NotFound Create failure arms sticky backoff instead of terminal", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		existingRequestID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation: existingRequestID,
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil).Times(2)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		mockClient.MockProtectionPolicies.EXPECT().
			Create(v4Converged.WithRequestID(ctx, existingRequestID), gomock.Any()).
			Return(nil, &converged.APIError{Kind: converged.ErrNotFound, StatusCode: 404, Message: "not found"})

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.False(t, isTerminalReconcileError(err))
		after, ok := requeueAfterFromError(err)
		assert.True(t, ok)
		assert.Equal(t, failedProtectionPolicyCreateRetryAfter, after)
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
		assert.Equal(t, "1", vha.Annotations[ProtectionPolicyCreateFailureCountAnnotation])
	})

	for _, authErr := range []*converged.APIError{
		{Kind: converged.ErrUnauthenticated, StatusCode: 401, Message: "unauthenticated"},
		{Kind: converged.ErrUnauthorized, StatusCode: 403, Message: "forbidden"},
	} {
		t.Run(fmt.Sprintf("HTTP %d Create failure keeps request-id and does not consume the budget", authErr.StatusCode), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			ctx := context.Background()
			existingRequestID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			vha := vhaDomainObj("d1", vhaClusterName)
			vha.Annotations = map[string]string{
				ProtectionPolicyCreationRequestIDAnnotation: existingRequestID,
			}
			r := newFakeReconciler(t, vha)
			mockClient := NewMockConvergedClient(ctrl)
			mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil).Times(2)
			expectDomainManager(mockClient, ctx)
			expectCategoryLookups(mockClient, ctx)
			mockClient.MockProtectionPolicies.EXPECT().
				Create(v4Converged.WithRequestID(ctx, existingRequestID), gomock.Any()).
				Return(nil, authErr)

			rctx := &nctx.VHADomainContext{
				Context:         ctx,
				ConvergedClient: mockClient.Client,
				VHADomain:       vha,
			}

			got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
			require.Error(t, err)
			assert.Nil(t, got)
			assert.False(t, isTerminalReconcileError(err))
			_, delayed := requeueAfterFromError(err)
			assert.False(t, delayed)
			assert.Equal(t, existingRequestID, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
			assert.Empty(t, vha.Annotations[ProtectionPolicyCreateFailureCountAnnotation])
			assert.Empty(t, vha.Annotations[ProtectionPolicyCreateRetryAfterAnnotation])
		})
	}

	t.Run("active retry-after skips mint and Create", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		fixedNow := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		oldNow := nowFunc
		nowFunc = func() time.Time { return fixedNow }
		t.Cleanup(func() { nowFunc = oldNow })

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreateRetryAfterAnnotation:   fixedNow.Add(10 * time.Minute).Format(time.RFC3339),
			ProtectionPolicyCreateFailureCountAnnotation: "1",
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		after, ok := requeueAfterFromError(err)
		assert.True(t, ok)
		assert.Equal(t, 10*time.Minute, after)
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
	})

	t.Run("exhausted failure budget is terminal without Create", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreateFailureCountAnnotation: fmt.Sprint(maxFailedProtectionPolicyCreateAttempts),
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.True(t, isTerminalReconcileError(err))
		assert.Contains(t, err.Error(), ProtectionPolicyCreateFailureCountAnnotation)
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
		cond := conditions.Get(vha, infrav1.VHADomainPCResourcesValidatedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, infrav1.VHADomainProtectionPolicyCreateFailedReason, cond.Reason)
		assert.Contains(t, cond.Message, ProtectionPolicyCreateFailureCountAnnotation)
	})

	t.Run("last allowed task failure becomes terminal and clears retry-after", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		fixedNow := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		oldNow := nowFunc
		nowFunc = func() time.Time { return fixedNow }
		t.Cleanup(func() { nowFunc = oldNow })

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreateRetryAfterAnnotation:   fixedNow.Add(-time.Minute).Format(time.RFC3339),
			ProtectionPolicyCreateFailureCountAnnotation: fmt.Sprint(maxFailedProtectionPolicyCreateAttempts - 1),
		}
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil).Times(2)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		mockClient.MockProtectionPolicies.EXPECT().Create(ctxWithRequestID(), gomock.Any()).
			Return(nil, fmt.Errorf("task %s failed: boom", "task-4"))

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.True(t, isTerminalReconcileError(err))
		assert.Equal(t, fmt.Sprint(maxFailedProtectionPolicyCreateAttempts), vha.Annotations[ProtectionPolicyCreateFailureCountAnnotation])
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreateRetryAfterAnnotation])
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])

		persisted := &infrav1.NutanixVirtualHADomain{}
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(vha), persisted))
		assert.Equal(t, fmt.Sprint(maxFailedProtectionPolicyCreateAttempts), persisted.Annotations[ProtectionPolicyCreateFailureCountAnnotation])
		assert.Empty(t, persisted.Annotations[ProtectionPolicyCreateRetryAfterAnnotation])
	})

	t.Run("Spec UUID Get non-NotFound error surfaces", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Spec.ProtectionPolicy = &infrav1.NutanixResourceIdentifier{
			Type: infrav1.NutanixIdentifierUUID,
			UUID: ptr.To(ppUUID),
		}
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().Get(ctx, ppUUID).Return(
			nil, errors.New("prism unavailable"))

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "failed to get protection policy")
	})

	t.Run("wrong PE count before Create", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, []string{peUUID0})
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "expected exactly 2 prism elements")
	})

	t.Run("Create success but missing ExtId", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)

		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		mockClient.MockProtectionPolicies.EXPECT().Create(ctxWithRequestID(), gomock.Any()).Return(
			&dpModels.ProtectionPolicy{Name: ptr.To(ppName)}, nil)

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "response missing ExtId")
	})

	t.Run("Create fails and re-find also fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		r := newFakeReconciler(t, vha)
		mockClient := NewMockConvergedClient(ctrl)

		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)
		expectDomainManager(mockClient, ctx)
		expectCategoryLookups(mockClient, ctx)
		mockClient.MockProtectionPolicies.EXPECT().Create(ctxWithRequestID(), gomock.Any()).Return(
			nil, errors.New("create failed"))
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return(
			nil, errors.New("list failed"))

		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}

		got, err := r.getOrCreateVHADomainProtectionPolicy(rctx, categories, peUUIDs)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "re-find also failed")
	})
}

func TestGetOrCreateVHADomainRecoveryPlan(t *testing.T) {
	const (
		rpUUID  = "rp-uuid-1"
		peUUID0 = "pe-uuid-0"
		peUUID1 = "pe-uuid-1"
		taskID  = "task-uuid-1"
		azURL   = "az://local"
	)
	peUUIDs := []string{peUUID0, peUUID1}
	peNames := []string{"pe-0", "pe-1"}
	subnetNames := [][]string{{"net-a"}, {"net-b"}}
	rpName := vhaRecoveryPlanName("d1", "default", 0)

	t.Run("adopts existing recovery plan by name", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().ListAllRecoveryPlans(ctx, "name=="+rpName).Return(&v3models.RecoveryPlanListIntentResponse{
			Entities: []*v3models.RecoveryPlanIntentResource{{
				Metadata: &v3models.RecoveryPlanMetadata{UUID: rpUUID},
				Spec:     &v3models.RecoveryPlan{Name: ptr.To(rpName)},
			}},
		}, nil)

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:       ctx,
			NutanixClient: &prismclientv3.Client{V3: mockV3},
			VHADomain:     vha,
		}

		got, err := r.getOrCreateVHADomainRecoveryPlan(rctx, "default", peUUIDs, peNames, subnetNames, 0, azURL)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, rpUUID, *got.UUID)
	})

	t.Run("creates recovery plan and waits for task", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().ListAllRecoveryPlans(ctx, "name=="+rpName).Return(&v3models.RecoveryPlanListIntentResponse{}, nil)
		mockV3.EXPECT().CreateRecoveryPlan(ctx, gomock.Any()).Return(&v3models.RecoveryPlanIntentResponse{
			Metadata: &v3models.RecoveryPlanMetadata{UUID: rpUUID},
			Status: &v3models.RecoveryPlanDefStatus{
				ExecutionContext: &v3models.ExecutionContext{TaskUUID: taskID},
			},
		}, nil)
		mockV3.EXPECT().GetTask(gomock.Any(), taskID).Return(&prismclientv3.TasksResponse{
			Status: ptr.To("SUCCEEDED"),
		}, nil)

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:       ctx,
			NutanixClient: &prismclientv3.Client{V3: mockV3},
			VHADomain:     vha,
		}

		got, err := r.getOrCreateVHADomainRecoveryPlan(rctx, "default", peUUIDs, peNames, subnetNames, 0, azURL)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, rpUUID, *got.UUID)
	})

	t.Run("rejects wrong PE count", func(t *testing.T) {
		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:   context.Background(),
			VHADomain: vhaDomainObj("d1", vhaClusterName),
		}
		got, err := r.getOrCreateVHADomainRecoveryPlan(rctx, "default", []string{peUUID0}, peNames, subnetNames, 0, azURL)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "expected exactly 2 prism elements")
	})

	t.Run("create error surfaces", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().ListAllRecoveryPlans(ctx, "name=="+rpName).Return(&v3models.RecoveryPlanListIntentResponse{}, nil)
		mockV3.EXPECT().CreateRecoveryPlan(ctx, gomock.Any()).Return(nil, errors.New("create failed"))

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:       ctx,
			NutanixClient: &prismclientv3.Client{V3: mockV3},
			VHADomain:     vha,
		}

		got, err := r.getOrCreateVHADomainRecoveryPlan(rctx, "default", peUUIDs, peNames, subnetNames, 0, azURL)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "failed to create recovery plan")
	})

	t.Run("create response missing task UUID", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().ListAllRecoveryPlans(ctx, "name=="+rpName).Return(&v3models.RecoveryPlanListIntentResponse{}, nil)
		mockV3.EXPECT().CreateRecoveryPlan(ctx, gomock.Any()).Return(&v3models.RecoveryPlanIntentResponse{
			Metadata: &v3models.RecoveryPlanMetadata{UUID: rpUUID},
			Status:   &v3models.RecoveryPlanDefStatus{},
		}, nil)

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:       ctx,
			NutanixClient: &prismclientv3.Client{V3: mockV3},
			VHADomain:     vha,
		}

		got, err := r.getOrCreateVHADomainRecoveryPlan(rctx, "default", peUUIDs, peNames, subnetNames, 0, azURL)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "missing task UUID")
	})
}

func TestProtectionPolicyIdentityHelpers_ErrorPaths(t *testing.T) {
	t.Run("clear is a no-op when annotations absent", func(t *testing.T) {
		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		rctx := &nctx.VHADomainContext{Context: ctx, VHADomain: vha}
		require.NoError(t, clearProtectionPolicyCreateAnnotations(nil, rctx))
	})

	t.Run("adopt records UUID and clears all create annotations in one patch", func(t *testing.T) {
		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation:  "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			ProtectionPolicyCreateRetryAfterAnnotation:   "2026-01-01T12:00:00Z",
			ProtectionPolicyCreateFailureCountAnnotation: "2",
		}
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		patches := 0
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vha.DeepCopy()).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
		rctx := &nctx.VHADomainContext{Context: ctx, VHADomain: vha}

		got, err := adoptProtectionPolicyIdentity(fakeClient, rctx, "pp-uuid")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "pp-uuid", *got.UUID)
		assert.Equal(t, 1, patches)
		for _, key := range protectionPolicyCreateAnnotations {
			assert.Empty(t, vha.Annotations[key], key)
		}

		persisted := &infrav1.NutanixVirtualHADomain{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(vha), persisted))
		require.NotNil(t, persisted.Spec.ProtectionPolicy)
		assert.Equal(t, "pp-uuid", *persisted.Spec.ProtectionPolicy.UUID)
		for _, key := range protectionPolicyCreateAnnotations {
			assert.Empty(t, persisted.Annotations[key], key)
		}
	})

	t.Run("adopt patch failure still records UUID in memory for the deferred patch", func(t *testing.T) {
		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		}
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vha.DeepCopy()).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return errors.New("apiserver unavailable")
				},
			}).Build()
		rctx := &nctx.VHADomainContext{Context: ctx, VHADomain: vha}

		got, err := adoptProtectionPolicyIdentity(fakeClient, rctx, "pp-uuid")
		require.Error(t, err)
		require.NotNil(t, got)
		require.NotNil(t, vha.Spec.ProtectionPolicy)
		assert.Equal(t, "pp-uuid", *vha.Spec.ProtectionPolicy.UUID)
		assert.Empty(t, vha.Annotations[ProtectionPolicyCreationRequestIDAnnotation])
	})
}

func TestRestoreSpecAfterReconcileNormalError(t *testing.T) {
	recordedPP := &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To("pp-uuid")}
	newObjs := func() (*infrav1.NutanixVirtualHADomain, *infrav1.NutanixVirtualHADomain) {
		orig := vhaDomainObj("d1", vhaClusterName)
		cur := orig.DeepCopy()
		cur.Spec.ProtectionPolicy = recordedPP
		cur.Spec.MovementGroups = []infrav1.NutanixMovementGroup{{}}
		return cur, orig
	}

	t.Run("terminal error requeues at resync interval without error", func(t *testing.T) {
		cur, orig := newObjs()
		res, err := restoreSpecAfterReconcileNormalError(cur, orig, &terminalReconcileError{err: errors.New("boom")})
		require.NoError(t, err)
		assert.Equal(t, vhaResyncInterval, res.RequeueAfter)
	})

	t.Run("delayed error requeues after its delay without error", func(t *testing.T) {
		cur, orig := newObjs()
		res, err := restoreSpecAfterReconcileNormalError(cur, orig, &delayedReconcileError{after: 7 * time.Minute, err: errors.New("boom")})
		require.NoError(t, err)
		assert.Equal(t, 7*time.Minute, res.RequeueAfter)
	})

	t.Run("other errors are returned", func(t *testing.T) {
		cur, orig := newObjs()
		res, err := restoreSpecAfterReconcileNormalError(cur, orig, errors.New("boom"))
		require.Error(t, err)
		assert.Zero(t, res.RequeueAfter)
	})

	t.Run("UUID ProtectionPolicy survives Spec restore; other generated fields do not", func(t *testing.T) {
		cur, orig := newObjs()
		_, _ = restoreSpecAfterReconcileNormalError(cur, orig, errors.New("boom"))
		require.NotNil(t, cur.Spec.ProtectionPolicy)
		assert.Equal(t, "pp-uuid", *cur.Spec.ProtectionPolicy.UUID)
		assert.Empty(t, cur.Spec.MovementGroups)
	})

	t.Run("name ProtectionPolicy is restored to the original", func(t *testing.T) {
		cur, orig := newObjs()
		cur.Spec.ProtectionPolicy = &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("pp")}
		_, _ = restoreSpecAfterReconcileNormalError(cur, orig, errors.New("boom"))
		assert.Nil(t, cur.Spec.ProtectionPolicy)
	})
}

func TestDeleteVHADomainProtectionPolicy(t *testing.T) {
	const ppUUID = "pp-uuid-1"
	ppName := vhaProtectionPolicyName("d1")

	t.Run("deletes Spec UUID directly", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Spec.ProtectionPolicy = &infrav1.NutanixResourceIdentifier{
			Type: infrav1.NutanixIdentifierUUID,
			UUID: ptr.To(ppUUID),
		}
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().Delete(ctx, ppUUID).Return(nil)

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}
		require.NoError(t, r.deleteVHADomainProtectionPolicy(rctx))
	})

	t.Run("Spec miss recovers CAPX name and deletes", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		// Create window: request-id persisted, Spec still empty, Prism already owns the policy.
		vha.Annotations = map[string]string{
			ProtectionPolicyCreationRequestIDAnnotation: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		}
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{{
			ExtId: ptr.To(ppUUID),
			Name:  ptr.To(ppName),
		}}, nil)
		mockClient.MockProtectionPolicies.EXPECT().Delete(ctx, ppUUID).Return(nil)

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}
		require.NoError(t, r.deleteVHADomainProtectionPolicy(rctx))
	})

	t.Run("Spec miss with no name hit is a no-op", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{}, nil)

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}
		require.NoError(t, r.deleteVHADomainProtectionPolicy(rctx))
	})

	t.Run("Delete NotFound is tolerated", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		vha.Spec.ProtectionPolicy = &infrav1.NutanixResourceIdentifier{
			Type: infrav1.NutanixIdentifierUUID,
			UUID: ptr.To(ppUUID),
		}
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().Delete(ctx, ppUUID).Return(
			&converged.APIError{Kind: converged.ErrNotFound, Message: "not found"})

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}
		require.NoError(t, r.deleteVHADomainProtectionPolicy(rctx))
	})

	t.Run("name lookup error surfaces", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vha := vhaDomainObj("d1", vhaClusterName)
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return(
			nil, errors.New("list failed"))

		r := &NutanixVirtualHADomainReconciler{}
		rctx := &nctx.VHADomainContext{
			Context:         ctx,
			ConvergedClient: mockClient.Client,
			VHADomain:       vha,
		}
		err := r.deleteVHADomainProtectionPolicy(rctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to find protection policy")
	})
}
