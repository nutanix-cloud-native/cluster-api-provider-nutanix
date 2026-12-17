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
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // suppress complaining on Deprecated package
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions" //nolint:staticcheck // suppress complaining on Deprecated package
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	mockconverged "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/mocks/converged"
	mocknutanixv3 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/mocks/nutanix"
	nctx "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/context"
	"github.com/nutanix-cloud-native/prism-go-client/converged"
	v4Converged "github.com/nutanix-cloud-native/prism-go-client/converged/v4"
	prismclientv3 "github.com/nutanix-cloud-native/prism-go-client/v3"
	projectModels "github.com/nutanix/ntnx-api-golang-clients/multidomain-go-client/v4/models/multidomain/v4/config"
	subnetModels "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/models/networking/v4/config"
	prismModels "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
	prismErrors "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/error"
	vmmCommonConfig "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/common/v1/config"
	vmmModels "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/vmm/v4/ahv/config"
	imageModels "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/vmm/v4/content"
)

// lifecycleCreateFixture holds shared constants and setup for create failure/recovery
// and VM-profile deploy regression tests.
type lifecycleCreateFixture struct {
	vmName       string
	vmUUID       string
	peUUID       string
	subnetUUID   string
	imageUUID    string
	profileUUID  string
	clusterName  string
	projectUUID  string
	projectName  string
	createTaskID string
	requestID    string
	ctx          context.Context
}

func newLifecycleCreateFixture() lifecycleCreateFixture {
	return lifecycleCreateFixture{
		vmName:       "test-vm",
		vmUUID:       "f47ac10b-58cc-4372-a567-0e02b2c3d479",
		peUUID:       "00056024-f4f2-a6f6-0000-00000000e7f4",
		subnetUUID:   "b8c6d9f0-4c5e-4c5e-8c5e-4c5e4c5e4c5e",
		imageUUID:    "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4c5e4",
		profileUUID:  "a19f0e7a-4a53-4edc-8da7-9f5a48ea8a01",
		clusterName:  "test-cluster",
		projectUUID:  "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4cabc",
		projectName:  "test-project",
		createTaskID: "create-task-uuid",
		requestID:    "c58c7742-7e3e-41d3-a333-d958095a799c",
		ctx:          context.Background(),
	}
}

func (f lifecycleCreateFixture) newMachineSpec(withProfile bool) infrav1.NutanixMachineSpec {
	spec := infrav1.NutanixMachineSpec{
		VCPUSockets:    2,
		VCPUsPerSocket: 1,
		MemorySize:     resource.MustParse("4Gi"),
		SystemDiskSize: resource.MustParse("40Gi"),
		BootType:       infrav1.NutanixBootTypeLegacy,
		Project:        &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To(f.projectName)},
		Image:          &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(f.imageUUID)},
		Cluster:        infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(f.peUUID)},
		Subnets:        []infrav1.NutanixResourceIdentifier{{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(f.subnetUUID)}},
		BootstrapRef: &corev1.ObjectReference{
			Kind:      infrav1.NutanixMachineBootstrapRefKindSecret,
			Name:      "bootstrap-secret",
			Namespace: "default",
		},
	}
	if withProfile {
		spec.VMProfile = &infrav1.NutanixResourceIdentifier{
			Type: infrav1.NutanixIdentifierUUID,
			UUID: ptr.To(f.profileUUID),
		}
	}
	return spec
}

func (f lifecycleCreateFixture) setupCreatePath(
	t *testing.T,
	ctrl *gomock.Controller,
	ntnxMachine *infrav1.NutanixMachine,
) (*MockConvergedClientWrapper, *nctx.MachineContext, *NutanixMachineReconciler, client.Client) {
	t.Helper()

	machine := &capiv1beta2.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: f.vmName},
		Spec:       capiv1beta2.MachineSpec{Version: "v1.28.0"},
	}
	cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: f.clusterName, Namespace: "default"}}
	ntnxCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{Name: f.clusterName, Namespace: "default"},
		Status: infrav1.NutanixClusterStatus{
			Conditions: capiv1beta1.Conditions{
				{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue},
			},
		},
	}

	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockV3Client := mocknutanixv3.NewMockService(ctrl)

	// AnyTimes so multi-reconcile recovery tests can re-enter the create/deploy path.
	mockConvergedClient.MockResourceGroups.EXPECT().ListPrismElements(f.ctx, "rg-uuid").Return(
		[]converged.PrismElementInfo{{ExtId: f.peUUID, Name: "pe_cluster"}}, nil).AnyTimes()
	mockConvergedClient.MockSubnets.EXPECT().Get(f.ctx, f.subnetUUID).Return(&subnetModels.Subnet{ExtId: ptr.To(f.subnetUUID)}, nil).AnyTimes()
	createdCategory := &prismModels.Category{
		ExtId: ptr.To("category-ext-id"),
		Key:   ptr.To(infrav1.DefaultCAPICategoryKeyForName),
		Value: ptr.To(f.clusterName),
	}
	gomock.InOrder(
		mockConvergedClient.MockCategories.EXPECT().List(f.ctx, gomock.Any()).Return([]prismModels.Category{}, nil),
		mockConvergedClient.MockCategories.EXPECT().Create(f.ctx, gomock.Any()).Return(createdCategory, nil),
		mockConvergedClient.MockCategories.EXPECT().List(f.ctx, gomock.Any()).Return([]prismModels.Category{*createdCategory}, nil).AnyTimes(),
	)
	mockConvergedClient.MockImages.EXPECT().Get(f.ctx, f.imageUUID).Return(&imageModels.Image{ExtId: ptr.To(f.imageUUID)}, nil).AnyTimes()
	mockConvergedClient.MockTasks.EXPECT().List(f.ctx, gomock.Any()).Return([]prismModels.Task{}, nil).AnyTimes()

	rctx := &nctx.MachineContext{
		Context:         f.ctx,
		Cluster:         cluster,
		Machine:         machine,
		NutanixMachine:  ntnxMachine,
		NutanixCluster:  ntnxCluster,
		NutanixClient:   &prismclientv3.Client{V3: mockV3Client},
		ConvergedClient: mockConvergedClient.Client,
		PCVersion:       "pc.7.5.0.5",
	}
	bootstrapSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bootstrap-secret", Namespace: "default"},
		Data:       map[string][]byte{"value": []byte("#!/bin/bash\necho 'bootstrap'")},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	require.NoError(t, capiv1beta2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(ntnxMachine, bootstrapSecret).
		WithStatusSubresource(ntnxMachine).
		Build()
	return mockConvergedClient, rctx, &NutanixMachineReconciler{Client: fakeClient}, fakeClient
}

func (f lifecycleCreateFixture) runGetOrCreateVM(r *NutanixMachineReconciler, rctx *nctx.MachineContext) (*vmmModels.Vm, error) {
	return r.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: ptr.To(f.projectUUID), Name: ptr.To(f.projectName)}, &projectModels.ResourceGroup{ExtId: ptr.To("rg-uuid")})
}

// restart returns the state a freshly started controller sees for the persisted
// NutanixMachine: new Prism mocks, nothing carried over in memory, and any VM
// create or profile deploy treated as a test failure.
func (f lifecycleCreateFixture) restart(
	t *testing.T,
	ctrl *gomock.Controller,
	c client.Client,
	key client.ObjectKey,
) (*MockConvergedClientWrapper, *nctx.MachineContext, *NutanixMachineReconciler) {
	t.Helper()

	persisted := &infrav1.NutanixMachine{}
	require.NoError(t, c.Get(f.ctx, key, persisted))

	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockDomainManager.EXPECT().GetPrismCentralVersion(f.ctx).Return("pc.7.5.0.5", nil)
	mockConvergedClient.MockVMs.EXPECT().CreateAsync(gomock.Any(), gomock.Any()).Times(0)
	mockConvergedClient.MockVMProfiles.EXPECT().DeployVmWithVmProfile(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	mockV3Client := mocknutanixv3.NewMockService(ctrl)
	mockV3Client.EXPECT().ListAllProject(f.ctx, "").Return(&prismclientv3.ProjectListResponse{
		Entities: []*prismclientv3.Project{{
			Metadata: &prismclientv3.Metadata{UUID: ptr.To(f.projectUUID)},
			Spec:     &prismclientv3.ProjectSpec{Name: f.projectName},
		}},
	}, nil).AnyTimes()

	rctx := &nctx.MachineContext{
		Context: f.ctx,
		Cluster: &capiv1beta2.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: f.clusterName, Namespace: "default"},
			Status: capiv1beta2.ClusterStatus{
				Initialization: capiv1beta2.ClusterInitializationStatus{InfrastructureProvisioned: ptr.To(true)},
			},
		},
		Machine: &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: f.vmName, Namespace: "default"},
			Spec:       capiv1beta2.MachineSpec{Version: "v1.28.0"},
		},
		NutanixMachine:  persisted,
		NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: f.clusterName, Namespace: "default"}},
		NutanixClient:   &prismclientv3.Client{V3: mockV3Client},
		ConvergedClient: mockConvergedClient.Client,
	}
	return mockConvergedClient, rctx, &NutanixMachineReconciler{Client: c}
}

// readyVM is a VM reconcileNormal can finish on without further Prism writes:
// already powered on, tagged with its provider ID, and reporting an address.
func (f lifecycleCreateFixture) readyVM(t *testing.T) *vmmModels.Vm {
	t.Helper()

	vm := vmmModels.NewVm()
	vm.Name = ptr.To(f.vmName)
	vm.ExtId = ptr.To(f.vmUUID)
	vm.PowerState = vmmModels.POWERSTATE_ON.Ref()
	vm.CustomAttributes = []string{vmCustomAttributePrefix4ProviderID + f.vmUUID}
	vm.Project = vmmModels.NewProjectReference()
	vm.Project.ExtId = ptr.To(f.projectUUID)

	addr := vmmCommonConfig.NewIPv4Address()
	addr.Value = ptr.To("10.0.0.10")
	info := vmmModels.NewVirtualEthernetNicNetworkInfo()
	info.Ipv4Config = vmmModels.NewIpv4Config()
	info.Ipv4Config.IpAddress = addr
	nic := vmmModels.NewNic()
	require.NoError(t, nic.SetNicNetworkInfo(*info))
	vm.Nics = []vmmModels.Nic{*nic}
	return vm
}

// assertAdoptedAfterRestart checks the restarted reconcile finished on the
// existing VM and that its identity reached the API server.
func (f lifecycleCreateFixture) assertAdoptedAfterRestart(t *testing.T, c client.Client, rctx *nctx.MachineContext, result reconcile.Result, err error) {
	t.Helper()

	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
	assert.True(t, rctx.NutanixMachine.Status.Ready)
	assert.Equal(t, f.vmUUID, rctx.NutanixMachine.Status.VmUUID)
	assert.Equal(t, GenerateProviderID(f.vmUUID), rctx.NutanixMachine.Spec.ProviderID)
	assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation])

	persisted := &infrav1.NutanixMachine{}
	require.NoError(t, c.Get(f.ctx, client.ObjectKeyFromObject(rctx.NutanixMachine), persisted))
	assert.Equal(t, f.vmUUID, persisted.Status.VmUUID)
	assert.Equal(t, GenerateProviderID(f.vmUUID), persisted.Spec.ProviderID)
}

// persistAnnotations writes the in-memory annotations to the API server, as the
// deferred patch at the end of Reconcile does.
func persistAnnotations(t *testing.T, c client.Client, m *infrav1.NutanixMachine) {
	t.Helper()

	stored := &infrav1.NutanixMachine{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(m), stored))
	base := stored.DeepCopy()
	stored.Annotations = m.Annotations
	require.NoError(t, c.Patch(context.Background(), stored, client.MergeFrom(base)))
}

const requestIDHeader = "NTNX-Request-Id"

// requestIDOf returns the request ID attached by v4Converged.WithRequestID.
// The header map sits under an unexported context key, so it is read off the
// context chain by reflection.
func requestIDOf(ctx context.Context) string {
	headersType := reflect.TypeOf(map[string]string{})
	for v := reflect.ValueOf(ctx); v.IsValid(); v = v.FieldByName("Context") {
		for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return ""
			}
			v = v.Elem()
		}
		if v.Kind() != reflect.Struct {
			return ""
		}
		if val := v.FieldByName("val"); val.IsValid() && val.Kind() == reflect.Interface && !val.IsNil() {
			if headers := val.Elem(); headers.Type() == headersType {
				if id := headers.MapIndex(reflect.ValueOf(requestIDHeader)); id.IsValid() {
					return id.String()
				}
			}
		}
	}
	return ""
}

func TestRequestIDOf(t *testing.T) {
	ctx, cancel := context.WithCancel(v4Converged.WithRequestID(context.Background(), "probe-id"))
	defer cancel()
	assert.Equal(t, "probe-id", requestIDOf(ctx))
	assert.Empty(t, requestIDOf(context.Background()))
}

// requestIDRecorder collects the request ID of every create/deploy call.
type requestIDRecorder struct{ ids []string }

func (r *requestIDRecorder) createAsync(op converged.Operation[vmmModels.Vm], err error) func(context.Context, *vmmModels.Vm) (converged.Operation[vmmModels.Vm], error) {
	return func(ctx context.Context, _ *vmmModels.Vm) (converged.Operation[vmmModels.Vm], error) {
		r.ids = append(r.ids, requestIDOf(ctx))
		return op, err
	}
}

func (r *requestIDRecorder) deploy(op converged.Operation[vmmModels.Vm], err error) func(context.Context, string, *vmmModels.DeployVmFromVmProfileParams) (converged.Operation[vmmModels.Vm], error) {
	return func(ctx context.Context, _ string, _ *vmmModels.DeployVmFromVmProfileParams) (converged.Operation[vmmModels.Vm], error) {
		r.ids = append(r.ids, requestIDOf(ctx))
		return op, err
	}
}

func TestNutanixMachineReconciler_getOrCreateVM_createFailureAndRecovery(t *testing.T) {
	f := newLifecycleCreateFixture()

	t.Run("pre-accept CreateAsync failure keeps request ID and reuses it on retry", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec:       f.newMachineSpec(false),
		}
		mockConvergedClient, rctx, reconciler, fakeClient := f.setupCreatePath(t, ctrl, ntnxMachine)

		recorder := &requestIDRecorder{}
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil).Times(2)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(gomock.Any(), gomock.Any()).
			DoAndReturn(recorder.createAsync(nil, errors.New("connection reset"))).Times(2)

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		requestID := rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation]
		require.NotEmpty(t, requestID)

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(f.ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
		assert.Equal(t, requestID, persisted.Annotations[VMCreationRequestIDAnnotation])

		// Simulate a later reconcile that reloads the durable request ID and retries Create.
		rctx.NutanixMachine = persisted.DeepCopy()
		vm, err = f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Equal(t, requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)

		require.Len(t, recorder.ids, 2)
		assert.Equal(t, requestID, recorder.ids[0])
		assert.Equal(t, requestID, recorder.ids[1])
	})

	succeededCreateTask := &prismModels.Task{
		ExtId:  ptr.To(f.createTaskID),
		Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		EntitiesAffected: []prismModels.EntityReference{
			{ExtId: ptr.To(f.vmUUID), Rel: ptr.To(vmEntityRel)},
		},
	}

	t.Run("accepted create with lost task status then restart reconciles to Ready without a second CreateAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec:       f.newMachineSpec(false),
		}
		mockConvergedClient, rctx, reconciler, fakeClient := f.setupCreatePath(t, ctrl, ntnxMachine)

		// The create path polls Tasks.Get instead of blocking in Wait.
		mockCreateOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		mockCreateOp.EXPECT().UUID().Return(f.createTaskID).AnyTimes()

		recorder := &requestIDRecorder{}
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(gomock.Any(), gomock.Any()).
			DoAndReturn(recorder.createAsync(mockCreateOp, nil)).Times(1)
		mockConvergedClient.MockTasks.EXPECT().Get(ctxWithRequestID(), f.createTaskID).
			Return(nil, errors.New("transient read error"))

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.True(t, isVMCreationInProgress(err))
		assert.Nil(t, vm)
		assert.Equal(t, f.createTaskID, rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation])
		requestID := rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation]
		require.NotEmpty(t, requestID)
		require.Equal(t, []string{requestID}, recorder.ids)
		persistAnnotations(t, fakeClient, rctx.NutanixMachine)

		restarted, rctx, reconciler := f.restart(t, ctrl, fakeClient, client.ObjectKeyFromObject(ntnxMachine))
		restarted.MockTasks.EXPECT().Get(f.ctx, f.createTaskID).Return(succeededCreateTask, nil)
		restarted.MockVMs.EXPECT().Get(f.ctx, f.vmUUID).Return(f.readyVM(t), nil)

		result, err := reconciler.reconcileNormal(rctx)
		f.assertAdoptedAfterRestart(t, fakeClient, rctx, result, err)
		assert.Equal(t, requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
	})

	t.Run("restart with persisted create-task annotation and no VmUUID reconciles to Ready without CreateAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: f.requestID,
					VMCreationTaskIDAnnotation:    f.createTaskID,
				},
			},
			Spec: f.newMachineSpec(false),
		}
		fakeClient := newGetOrCreateVMFakeClient(t, ntnxMachine)

		restarted, rctx, reconciler := f.restart(t, ctrl, fakeClient, client.ObjectKeyFromObject(ntnxMachine))
		restarted.MockTasks.EXPECT().Get(f.ctx, f.createTaskID).Return(succeededCreateTask, nil)
		restarted.MockVMs.EXPECT().Get(f.ctx, f.vmUUID).Return(f.readyVM(t), nil)

		result, err := reconciler.reconcileNormal(rctx)
		f.assertAdoptedAfterRestart(t, fakeClient, rctx, result, err)
		assert.Equal(t, f.requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
	})

	t.Run("CreateAsync response lost after Prism accepted then restart adopts the VM by name without a second CreateAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec:       f.newMachineSpec(false),
		}
		mockConvergedClient, rctx, reconciler, fakeClient := f.setupCreatePath(t, ctrl, ntnxMachine)

		recorder := &requestIDRecorder{}
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(gomock.Any(), gomock.Any()).
			DoAndReturn(recorder.createAsync(nil, errors.New("connection reset"))).Times(1)

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation])
		requestID := rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation]
		require.Equal(t, []string{requestID}, recorder.ids)
		persistAnnotations(t, fakeClient, rctx.NutanixMachine)

		readyVM := f.readyVM(t)
		restarted, rctx, reconciler := f.restart(t, ctrl, fakeClient, client.ObjectKeyFromObject(ntnxMachine))
		restarted.MockVMs.EXPECT().List(f.ctx, FilterMatcher{ContainsExtId: f.vmName}).Return([]vmmModels.Vm{*readyVM}, nil)
		restarted.MockVMs.EXPECT().Get(f.ctx, f.vmUUID).Return(readyVM, nil)

		result, err := reconciler.reconcileNormal(rctx)
		f.assertAdoptedAfterRestart(t, fakeClient, rctx, result, err)
	})

	t.Run("persisted request ID with no VM in Prism replays CreateAsync with that exact ID", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: f.requestID,
				},
			},
			Spec: f.newMachineSpec(false),
		}
		mockConvergedClient, rctx, reconciler, _ := f.setupCreatePath(t, ctrl, ntnxMachine)

		createdVM := vmmModels.NewVm()
		createdVM.Name = ptr.To(f.vmName)
		createdVM.ExtId = ptr.To(f.vmUUID)
		mockCreateOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		mockCreateOp.EXPECT().UUID().Return(f.createTaskID).AnyTimes()
		mockCreateOp.EXPECT().Wait(gomock.Any()).Return([]*vmmModels.Vm{createdVM}, nil)

		recorder := &requestIDRecorder{}
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(gomock.Any(), gomock.Any()).
			DoAndReturn(recorder.createAsync(mockCreateOp, nil)).Times(1)
		mockConvergedClient.MockTasks.EXPECT().Get(ctxWithRequestID(), f.createTaskID).Return(&prismModels.Task{
			ExtId:  ptr.To(f.createTaskID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, f.vmUUID, rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, f.requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Equal(t, []string{f.requestID}, recorder.ids)
	})

	t.Run("sticky task failure arms backoff and the retry after expiry uses a new request ID", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		oldNow := nowFunc
		nowFunc = func() time.Time { return now }
		t.Cleanup(func() { nowFunc = oldNow })

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec:       f.newMachineSpec(false),
		}
		mockConvergedClient, rctx, reconciler, fakeClient := f.setupCreatePath(t, ctrl, ntnxMachine)

		const failedTaskID, retryTaskID = "failed-create-task-uuid", "retry-create-task-uuid"
		failedOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		failedOp.EXPECT().UUID().Return(failedTaskID).AnyTimes()
		createdVM := vmmModels.NewVm()
		createdVM.Name = ptr.To(f.vmName)
		createdVM.ExtId = ptr.To(f.vmUUID)
		retryOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		retryOp.EXPECT().UUID().Return(retryTaskID).AnyTimes()
		retryOp.EXPECT().Wait(gomock.Any()).Return([]*vmmModels.Vm{createdVM}, nil)

		recorder := &requestIDRecorder{}
		// First reconcile: FindVM, then the post-failure adopt recheck. Second reconcile: FindVM.
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil).Times(3)
		gomock.InOrder(
			mockConvergedClient.MockVMs.EXPECT().CreateAsync(gomock.Any(), gomock.Any()).
				DoAndReturn(recorder.createAsync(failedOp, nil)),
			mockConvergedClient.MockVMs.EXPECT().CreateAsync(gomock.Any(), gomock.Any()).
				DoAndReturn(recorder.createAsync(retryOp, nil)),
		)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), failedTaskID).Return(&prismModels.Task{
			ExtId:         ptr.To(failedTaskID),
			Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
			ErrorMessages: []prismErrors.AppMessage{{Code: ptr.To("VMM-10000"), Message: ptr.To("internal error")}},
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), retryTaskID).Return(&prismModels.Task{
			ExtId:  ptr.To(retryTaskID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).AnyTimes()

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		require.Len(t, recorder.ids, 1)
		firstRequestID := recorder.ids[0]
		require.NotEmpty(t, firstRequestID)

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(f.ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
		assert.Empty(t, persisted.Annotations[VMCreationRequestIDAnnotation])
		assert.Equal(t, "1", persisted.Annotations[VMCreateFailureCountAnnotation])
		require.NotEmpty(t, persisted.Annotations[VMCreateRetryAfterAnnotation])

		now = now.Add(failedVMCreateRetryAfter + time.Minute)
		rctx.NutanixMachine = persisted.DeepCopy()

		vm, err = f.runGetOrCreateVM(reconciler, rctx)
		require.NoError(t, err)
		require.NotNil(t, vm)
		require.Len(t, recorder.ids, 2)
		secondRequestID := recorder.ids[1]
		require.NotEmpty(t, secondRequestID)
		assert.NotEqual(t, firstRequestID, secondRequestID)
		assert.Equal(t, secondRequestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation])

		require.NoError(t, fakeClient.Get(f.ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
		assert.Equal(t, secondRequestID, persisted.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, persisted.Annotations[VMCreateRetryAfterAnnotation])
		assert.Empty(t, persisted.Annotations[VMCreateFailureCountAnnotation])
	})
}

func TestNutanixMachineReconciler_getOrCreateVM_vmProfileDeploy(t *testing.T) {
	f := newLifecycleCreateFixture()

	expectProfileGet := func(mock *MockConvergedClientWrapper) {
		profile := vmmModels.NewVmProfile()
		profile.ExtId = ptr.To(f.profileUUID)
		profile.ProjectExtId = ptr.To(f.projectUUID)
		profile.VmConfiguration = vmmModels.NewVmProfileVmConfiguration()
		mock.MockVMProfiles.EXPECT().Get(f.ctx, f.profileUUID).Return(profile, nil)
	}

	t.Run("happy path deploys with request ID and sets VmUUID", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				// Pre-seed so DeployVmWithVmProfile must reuse this request-id
				// (same idempotency key path as traditional CreateVm).
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: f.requestID,
				},
			},
			Spec: f.newMachineSpec(true),
		}
		mockConvergedClient, rctx, reconciler, fakeClient := f.setupCreatePath(t, ctrl, ntnxMachine)
		expectProfileGet(mockConvergedClient)

		createdVM := vmmModels.NewVm()
		createdVM.Name = ptr.To(f.vmName)
		createdVM.ExtId = ptr.To(f.vmUUID)
		mockOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		mockOp.EXPECT().UUID().Return("deploy-task-uuid").AnyTimes()
		mockOp.EXPECT().Wait(gomock.Any()).Return([]*vmmModels.Vm{createdVM}, nil)

		recorder := &requestIDRecorder{}
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMProfiles.EXPECT().
			DeployVmWithVmProfile(gomock.Any(), f.profileUUID, gomock.Any()).
			DoAndReturn(recorder.deploy(mockOp, nil)).Times(1)

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, f.vmUUID, rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, GenerateProviderID(f.vmUUID), rctx.NutanixMachine.Spec.ProviderID)
		assert.Equal(t, f.requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Equal(t, []string{f.requestID}, recorder.ids)

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(f.ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
		assert.Equal(t, f.requestID, persisted.Annotations[VMCreationRequestIDAnnotation])
	})

	t.Run("retriable deploy failure keeps request ID and reuses it on retry", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec:       f.newMachineSpec(true),
		}
		mockConvergedClient, rctx, reconciler, fakeClient := f.setupCreatePath(t, ctrl, ntnxMachine)
		expectProfileGet(mockConvergedClient)
		expectProfileGet(mockConvergedClient)

		recorder := &requestIDRecorder{}
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil).Times(2)
		mockConvergedClient.MockVMProfiles.EXPECT().
			DeployVmWithVmProfile(gomock.Any(), f.profileUUID, gomock.Any()).
			DoAndReturn(recorder.deploy(nil, errors.New("connection reset"))).Times(2)

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		requestID := rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation]
		require.NotEmpty(t, requestID)

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(f.ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
		rctx.NutanixMachine = persisted.DeepCopy()

		vm, err = f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Equal(t, requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)

		require.Len(t, recorder.ids, 2)
		assert.Equal(t, requestID, recorder.ids[0])
		assert.Equal(t, requestID, recorder.ids[1])
	})

	t.Run("deploy accepted but Wait fails then restart adopts the VM by name without a second deploy", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec:       f.newMachineSpec(true),
		}
		mockConvergedClient, rctx, reconciler, fakeClient := f.setupCreatePath(t, ctrl, ntnxMachine)
		expectProfileGet(mockConvergedClient)

		// Profile deploy blocks in Wait and records no task annotation, so after a
		// lost response only FindVM by name can prevent a second deploy.
		mockOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		mockOp.EXPECT().UUID().Return("deploy-task-uuid").AnyTimes()
		mockOp.EXPECT().Wait(gomock.Any()).Return(nil, errors.New("connection reset"))

		recorder := &requestIDRecorder{}
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMProfiles.EXPECT().
			DeployVmWithVmProfile(gomock.Any(), f.profileUUID, gomock.Any()).
			DoAndReturn(recorder.deploy(mockOp, nil)).Times(1)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).AnyTimes()

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Empty(t, rctx.NutanixMachine.Status.VmUUID)
		requestID := rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation]
		require.Equal(t, []string{requestID}, recorder.ids)
		persistAnnotations(t, fakeClient, rctx.NutanixMachine)

		readyVM := f.readyVM(t)
		restarted, rctx, reconciler := f.restart(t, ctrl, fakeClient, client.ObjectKeyFromObject(ntnxMachine))
		restarted.MockVMs.EXPECT().List(f.ctx, FilterMatcher{ContainsExtId: f.vmName}).Return([]vmmModels.Vm{*readyVM}, nil)
		restarted.MockVMs.EXPECT().Get(f.ctx, f.vmUUID).Return(readyVM, nil)

		result, err := reconciler.reconcileNormal(rctx)
		f.assertAdoptedAfterRestart(t, fakeClient, rctx, result, err)
	})

	t.Run("non-retryable deploy failure sets failureReason", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec:       f.newMachineSpec(true),
		}
		mockConvergedClient, rctx, reconciler, _ := f.setupCreatePath(t, ctrl, ntnxMachine)
		expectProfileGet(mockConvergedClient)

		recorder := &requestIDRecorder{}
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMProfiles.EXPECT().
			DeployVmWithVmProfile(gomock.Any(), f.profileUUID, gomock.Any()).
			DoAndReturn(recorder.deploy(nil, &converged.APIError{Kind: converged.ErrNotFound, Message: "profile deploy not found"}))

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		require.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *rctx.NutanixMachine.Status.FailureReason)
		require.Len(t, recorder.ids, 1)
		assert.Equal(t, recorder.ids[0], rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
	})
}

func TestNutanixMachineReconciler_ReconcileDelete_lifecycleRecovery(t *testing.T) {
	const (
		vmName      = "test-vm"
		vmUUID      = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID    = "delete-task-uuid-123"
		newTaskUUID = "delete-task-uuid-456"
	)

	newDeleteMachine := func(annotations map[string]string) *infrav1.NutanixMachine {
		return &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-machine",
				Namespace:   "default",
				Finalizers:  []string{infrav1.NutanixMachineFinalizer},
				Annotations: annotations,
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
	}

	newDeleteFakeClient := func(t *testing.T, ntnxMachine *infrav1.NutanixMachine) client.Client {
		t.Helper()
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		require.NoError(t, capiv1beta2.AddToScheme(scheme))
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(ntnxMachine.DeepCopy()).Build()
	}

	// reloadDeleteContext returns what a restarted controller sees: the persisted
	// NutanixMachine plus fresh Prism mocks that fail the test on any DeleteAsync.
	reloadDeleteContext := func(t *testing.T, ctrl *gomock.Controller, c client.Client, key client.ObjectKey) (*MockConvergedClientWrapper, *nctx.MachineContext, *NutanixMachineReconciler) {
		t.Helper()
		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, c.Get(context.Background(), key, persisted))

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), gomock.Any()).Times(0)

		rctx := &nctx.MachineContext{
			Context:         context.Background(),
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  persisted,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}
		return mockConvergedClient, rctx, &NutanixMachineReconciler{Client: c}
	}

	t.Run("persisted QUEUED delete-task annotation survives restart without DeleteAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := newDeleteMachine(map[string]string{VMDeletionTaskIDAnnotation: taskUUID})
		fakeClient := newDeleteFakeClient(t, ntnxMachine)
		key := client.ObjectKeyFromObject(ntnxMachine)

		mockConvergedClient, rctx, reconciler := reloadDeleteContext(t, ctrl, fakeClient, key)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_QUEUED),
		}, nil)

		result, err := reconciler.reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, taskUUID, rctx.NutanixMachine.Annotations[VMDeletionTaskIDAnnotation])
		persistAnnotations(t, fakeClient, rctx.NutanixMachine)

		mockConvergedClient, rctx, reconciler = reloadDeleteContext(t, ctrl, fakeClient, key)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_QUEUED),
		}, nil)

		result, err = reconciler.reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, taskUUID, rctx.NutanixMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, rctx.NutanixMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	// VmHasTaskInProgress only reports whether some task is running on the VM, so a
	// task found this way is not adopted into VMDeletionTaskIDAnnotation; the next
	// reconcile re-lists until the task finishes.
	t.Run("crash window without annotation requeues without DeleteAsync while Prism has an in-progress task on the VM", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := newDeleteMachine(nil)
		fakeClient := newDeleteFakeClient(t, ntnxMachine)
		key := client.ObjectKeyFromObject(ntnxMachine)
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)

		mockConvergedClient, rctx, reconciler := reloadDeleteContext(t, ctrl, fakeClient, key)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return([]prismModels.Task{{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_RUNNING),
		}}, nil)

		result, err := reconciler.reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, rctx.NutanixMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("FAILED delete-task annotation clears, then restart submits a new DeleteAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := newDeleteMachine(map[string]string{VMDeletionTaskIDAnnotation: taskUUID})
		fakeClient := newDeleteFakeClient(t, ntnxMachine)
		key := client.ObjectKeyFromObject(ntnxMachine)
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)

		mockConvergedClient, rctx, reconciler := reloadDeleteContext(t, ctrl, fakeClient, key)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_FAILED),
		}, nil)
		// FAILED tasks enrich the error with failed subtasks via Tasks.List.
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil)

		result, err := reconciler.reconcileDelete(rctx)
		require.Error(t, err)
		assert.Equal(t, reconcile.Result{}, result)
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Equal(t, infrav1.DeletionFailed, v1beta1conditions.GetReason(rctx.NutanixMachine, infrav1.VMProvisionedCondition))
		persistAnnotations(t, fakeClient, rctx.NutanixMachine)

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(context.Background(), key, persisted))
		assert.Empty(t, persisted.Annotations[VMDeletionTaskIDAnnotation])

		mockConvergedClient = NewMockConvergedClient(ctrl)
		rctx = &nctx.MachineContext{
			Context:         context.Background(),
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  persisted.DeepCopy(),
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler = &NutanixMachineReconciler{Client: fakeClient}
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return([]prismModels.Task{}, nil)
		mockOp := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockOp.EXPECT().UUID().Return(newTaskUUID).AnyTimes()
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOp, nil).Times(1)
		expectDeleteTaskRunning(mockConvergedClient, newTaskUUID)

		result, err = reconciler.reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, newTaskUUID, rctx.NutanixMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, rctx.NutanixMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("RUNNING keeps persisted annotation across restart, then SUCCEEDED removes finalizers", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := newDeleteMachine(map[string]string{VMDeletionTaskIDAnnotation: taskUUID})
		fakeClient := newDeleteFakeClient(t, ntnxMachine)
		key := client.ObjectKeyFromObject(ntnxMachine)

		mockConvergedClient, rctx, reconciler := reloadDeleteContext(t, ctrl, fakeClient, key)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_RUNNING),
		}, nil)

		result, err := reconciler.reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, taskUUID, rctx.NutanixMachine.Annotations[VMDeletionTaskIDAnnotation])
		persistAnnotations(t, fakeClient, rctx.NutanixMachine)

		mockConvergedClient, rctx, reconciler = reloadDeleteContext(t, ctrl, fakeClient, key)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(nil, converged.ErrNotFound)

		result, err = reconciler.reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.NotContains(t, rctx.NutanixMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})
}
