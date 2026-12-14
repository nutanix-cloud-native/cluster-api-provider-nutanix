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
	prismclientv3 "github.com/nutanix-cloud-native/prism-go-client/v3"
	projectModels "github.com/nutanix/ntnx-api-golang-clients/multidomain-go-client/v4/models/multidomain/v4/config"
	subnetModels "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/models/networking/v4/config"
	prismModels "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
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
			UUID: ptr.To("a19f0e7a-4a53-4edc-8da7-9f5a48ea8a01"),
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
	_ = infrav1.AddToScheme(scheme)
	_ = capiv1beta2.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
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

		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil).Times(2)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctxWithRequestID(), gomock.Any()).
			Return(nil, errors.New("connection reset")).Times(2)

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
	})

	t.Run("accepted create with lost task status then recovers without a second CreateAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec:       f.newMachineSpec(false),
		}
		mockConvergedClient, rctx, reconciler, _ := f.setupCreatePath(t, ctrl, ntnxMachine)

		createdVM := vmmModels.NewVm()
		createdVM.Name = ptr.To(f.vmName)
		createdVM.ExtId = ptr.To(f.vmUUID)

		mockCreateOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		mockCreateOp.EXPECT().UUID().Return(f.createTaskID).AnyTimes()
		// Recovery polls Tasks.Get + VMs.Get; CreateAsync must not call Wait.

		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctxWithRequestID(), gomock.Any()).Return(mockCreateOp, nil).Times(1)
		gomock.InOrder(
			mockConvergedClient.MockTasks.EXPECT().Get(ctxWithRequestID(), f.createTaskID).
				Return(nil, errors.New("transient read error")),
			mockConvergedClient.MockTasks.EXPECT().Get(f.ctx, f.createTaskID).Return(&prismModels.Task{
				ExtId:  ptr.To(f.createTaskID),
				Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
				EntitiesAffected: []prismModels.EntityReference{
					{ExtId: ptr.To(f.vmUUID), Rel: ptr.To(vmEntityRel)},
				},
			}, nil),
		)
		mockConvergedClient.MockVMs.EXPECT().Get(f.ctx, f.vmUUID).Return(createdVM, nil)

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.True(t, isVMCreationInProgress(err))
		assert.Nil(t, vm)
		assert.Equal(t, f.createTaskID, rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation])
		requestID := rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation]
		require.NotEmpty(t, requestID)

		// Controller "restart": poll the recorded create task and adopt the VM.
		vm, err = reconciler.pollPendingVMCreation(rctx, f.createTaskID)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, f.vmUUID, ptr.Deref(vm.ExtId, ""))
		assert.Equal(t, f.vmUUID, rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, GenerateProviderID(f.vmUUID), rctx.NutanixMachine.Spec.ProviderID)
		assert.Equal(t, requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation])
	})

	t.Run("restart after accept before VmUUID with create-task annotation adopts without CreateAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		createdVM := vmmModels.NewVm()
		createdVM.Name = ptr.To(f.vmName)
		createdVM.ExtId = ptr.To(f.vmUUID)

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: f.requestID,
					VMCreationTaskIDAnnotation:    f.createTaskID,
				},
			},
		}
		fakeClient := newGetOrCreateVMFakeClient(t, ntnxMachine)
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(f.ctx, f.createTaskID).Return(&prismModels.Task{
			ExtId:  ptr.To(f.createTaskID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
			EntitiesAffected: []prismModels.EntityReference{
				{ExtId: ptr.To(f.vmUUID), Rel: ptr.To(vmEntityRel)},
			},
		}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(f.ctx, f.vmUUID).Return(createdVM, nil)

		rctx := &nctx.MachineContext{
			Context:         f.ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: f.vmName}},
			NutanixMachine:  ntnxMachine.DeepCopy(),
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{Client: fakeClient}

		vm, err := reconciler.pollPendingVMCreation(rctx, f.createTaskID)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, f.vmUUID, rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, GenerateProviderID(f.vmUUID), rctx.NutanixMachine.Spec.ProviderID)
		assert.Equal(t, f.requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation])
	})

	t.Run("restart before VmUUID with only request ID replays CreateAsync once with same ID", func(t *testing.T) {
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

		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctxWithRequestID(), gomock.Any()).Return(mockCreateOp, nil).Times(1)
		mockConvergedClient.MockTasks.EXPECT().Get(ctxWithRequestID(), f.createTaskID).Return(&prismModels.Task{
			ExtId:  ptr.To(f.createTaskID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, f.vmUUID, rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, f.requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
	})

	t.Run("does not CreateAsync when FindVM already returns the VM", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		found := vmmModels.NewVm()
		found.Name = ptr.To(f.vmName)
		found.ExtId = ptr.To(f.vmUUID)
		found.PowerState = vmmModels.POWERSTATE_ON.Ref()
		found.Project = vmmModels.NewProjectReference()
		found.Project.ExtId = ptr.To(f.projectUUID)

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: f.requestID,
				},
			},
		}
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, FilterMatcher{ContainsExtId: f.vmName}).Return([]vmmModels.Vm{*found}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(f.ctx, f.vmUUID).Return(found, nil)

		rctx := &nctx.MachineContext{
			Context:         f.ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: f.vmName}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: f.clusterName, Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
			PCVersion:       "pc.7.5.0.5",
		}
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}

		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: ptr.To(f.projectUUID), Name: ptr.To(f.projectName)}, nil)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, f.vmUUID, rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, f.requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
	})

	t.Run("after sticky backoff expires mints a new request ID for CreateAsync", func(t *testing.T) {
		fixedNow := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		oldNow := nowFunc
		nowFunc = func() time.Time { return fixedNow }
		t.Cleanup(func() { nowFunc = oldNow })

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		oldRequestID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					// Expired backoff; request ID already cleared by sticky recovery.
					VMCreateRetryAfterAnnotation:   fixedNow.Add(-time.Minute).Format(time.RFC3339),
					VMCreateFailureCountAnnotation: "1",
				},
			},
			Spec: f.newMachineSpec(false),
		}
		mockConvergedClient, rctx, reconciler, fakeClient := f.setupCreatePath(t, ctrl, ntnxMachine)

		createdVM := vmmModels.NewVm()
		createdVM.Name = ptr.To(f.vmName)
		createdVM.ExtId = ptr.To(f.vmUUID)
		mockCreateOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		mockCreateOp.EXPECT().UUID().Return(f.createTaskID).AnyTimes()
		mockCreateOp.EXPECT().Wait(gomock.Any()).Return([]*vmmModels.Vm{createdVM}, nil)

		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctxWithRequestID(), gomock.Any()).Return(mockCreateOp, nil).Times(1)
		mockConvergedClient.MockTasks.EXPECT().Get(ctxWithRequestID(), f.createTaskID).Return(&prismModels.Task{
			ExtId:  ptr.To(f.createTaskID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.NoError(t, err)
		require.NotNil(t, vm)
		newRequestID := rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation]
		require.NotEmpty(t, newRequestID)
		assert.NotEqual(t, oldRequestID, newRequestID)
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation])

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(f.ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
		assert.Equal(t, newRequestID, persisted.Annotations[VMCreationRequestIDAnnotation])
	})
}

func TestNutanixMachineReconciler_getOrCreateVM_vmProfileDeploy(t *testing.T) {
	f := newLifecycleCreateFixture()
	profileUUID := "a19f0e7a-4a53-4edc-8da7-9f5a48ea8a01"

	expectProfileGet := func(mock *MockConvergedClientWrapper) {
		profile := vmmModels.NewVmProfile()
		profile.ExtId = ptr.To(profileUUID)
		profile.ProjectExtId = ptr.To(f.projectUUID)
		profile.VmConfiguration = vmmModels.NewVmProfileVmConfiguration()
		mock.MockVMProfiles.EXPECT().Get(f.ctx, profileUUID).Return(profile, nil)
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

		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMProfiles.EXPECT().
			DeployVmWithVmProfile(ctxWithRequestID(), profileUUID, gomock.Any()).
			Return(mockOp, nil).Times(1)

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, f.vmUUID, rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, GenerateProviderID(f.vmUUID), rctx.NutanixMachine.Spec.ProviderID)
		assert.Equal(t, f.requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])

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

		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil).Times(2)
		mockConvergedClient.MockVMProfiles.EXPECT().
			DeployVmWithVmProfile(ctxWithRequestID(), profileUUID, gomock.Any()).
			Return(nil, errors.New("connection reset")).Times(2)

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
	})

	t.Run("FindVM hit skips DeployVmWithVmProfile", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		found := vmmModels.NewVm()
		found.Name = ptr.To(f.vmName)
		found.ExtId = ptr.To(f.vmUUID)
		found.PowerState = vmmModels.POWERSTATE_ON.Ref()
		found.Project = vmmModels.NewProjectReference()
		found.Project.ExtId = ptr.To(f.projectUUID)

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: f.requestID,
				},
			},
			Spec: f.newMachineSpec(true),
		}
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, FilterMatcher{ContainsExtId: f.vmName}).Return([]vmmModels.Vm{*found}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(f.ctx, f.vmUUID).Return(found, nil)

		rctx := &nctx.MachineContext{
			Context:         f.ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: f.vmName}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: f.clusterName, Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
			PCVersion:       "pc.7.5.0.5",
		}
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}

		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: ptr.To(f.projectUUID), Name: ptr.To(f.projectName)}, nil)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, f.vmUUID, rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, f.requestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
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

		mockConvergedClient.MockVMs.EXPECT().List(f.ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockVMProfiles.EXPECT().
			DeployVmWithVmProfile(ctxWithRequestID(), profileUUID, gomock.Any()).
			Return(nil, &converged.APIError{Kind: converged.ErrNotFound, Message: "profile deploy not found"})

		vm, err := f.runGetOrCreateVM(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		require.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *rctx.NutanixMachine.Status.FailureReason)
		assert.NotEmpty(t, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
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

	t.Run("restart mid-delete with QUEUED task keeps annotation and does not DeleteAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := newDeleteMachine(map[string]string{VMDeletionTaskIDAnnotation: taskUUID})
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_QUEUED),
		}, nil)

		rctx := &nctx.MachineContext{
			Context:         context.Background(),
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("crash window without annotation requeues when Prism still has in-progress delete", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := newDeleteMachine(nil)
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_RUNNING),
		}}, nil)

		rctx := &nctx.MachineContext{
			Context:         context.Background(),
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Empty(t, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("failed delete task then next reconcile submits a new DeleteAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := newDeleteMachine(map[string]string{VMDeletionTaskIDAnnotation: taskUUID})
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_FAILED),
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil)

		rctx := &nctx.MachineContext{
			Context:         context.Background(),
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{}

		result, err := reconciler.reconcileDelete(rctx)
		require.Error(t, err)
		assert.Equal(t, reconcile.Result{}, result)
		assert.Empty(t, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Equal(t, infrav1.DeletionFailed, v1beta1conditions.GetReason(ntnxMachine, infrav1.VMProvisionedCondition))
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)

		// Next reconcile: annotation cleared, VM still present → submit a new delete.
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil)
		mockOp := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockOp.EXPECT().UUID().Return(newTaskUUID).AnyTimes()
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOp, nil).Times(1)
		expectDeleteTaskRunning(mockConvergedClient, newTaskUUID)

		result, err = reconciler.reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, newTaskUUID, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("restart then complete: RUNNING keep annotation then SUCCEEDED removes finalizers", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ntnxMachine := newDeleteMachine(map[string]string{VMDeletionTaskIDAnnotation: taskUUID})
		mockConvergedClient := NewMockConvergedClient(ctrl)
		gomock.InOrder(
			mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
				ExtId:  ptr.To(taskUUID),
				Status: ptr.To(prismModels.TASKSTATUS_RUNNING),
			}, nil),
			mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
				ExtId:  ptr.To(taskUUID),
				Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
			}, nil),
		)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(nil, converged.ErrNotFound)

		rctx := &nctx.MachineContext{
			Context:         context.Background(),
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{}

		result, err := reconciler.reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)

		result, err = reconciler.reconcileDelete(rctx)
		require.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)
		assert.Empty(t, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.NotContains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})
}
