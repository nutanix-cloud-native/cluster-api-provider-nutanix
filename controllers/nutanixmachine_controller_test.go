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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	converged "github.com/nutanix-cloud-native/prism-go-client/converged"
	v4Converged "github.com/nutanix-cloud-native/prism-go-client/converged/v4"
	credentialTypes "github.com/nutanix-cloud-native/prism-go-client/environment/credentials"
	prismclientv3 "github.com/nutanix-cloud-native/prism-go-client/v3"
	clustermgmtconfig "github.com/nutanix/ntnx-api-golang-clients/clustermgmt-go-client/v4/models/clustermgmt/v4/config"
	projectModels "github.com/nutanix/ntnx-api-golang-clients/multidomain-go-client/v4/models/multidomain/v4/config"
	subnetModels "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/models/networking/v4/config"
	prismModels "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
	prismErrors "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/error"
	vmmCommonConfig "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/common/v1/config"
	vmmModels "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/vmm/v4/ahv/config"
	imageModels "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/vmm/v4/content"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // suppress complaining on Deprecated package
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions" //nolint:staticcheck // suppress complaining on Deprecated package
	v1beta1patch "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"           //nolint:staticcheck // suppress complaining on Deprecated package
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	mockconverged "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/mocks/converged"
	mockctlclient "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/mocks/ctlclient"
	mockmeta "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/mocks/k8sapimachinery"
	mockk8sclient "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/mocks/k8sclient"
	mocknutanixv3 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/mocks/nutanix"
	nctx "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/context"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/services"
)

func TestNutanixMachineReconciler(t *testing.T) {
	g := NewWithT(t)

	_ = Describe("NutanixMachineReconciler", func() {
		var (
			reconciler  *NutanixMachineReconciler
			ctx         context.Context
			ntnxMachine *infrav1.NutanixMachine
			machine     *capiv1beta2.Machine
			ntnxCluster *infrav1.NutanixCluster
			fdObj       *infrav1.NutanixFailureDomain
			r           string
		)

		BeforeEach(func() {
			ctx = context.Background()
			r = util.RandomString(10)
			reconciler = &NutanixMachineReconciler{
				Client: k8sClient,
				Scheme: runtime.NewScheme(),
			}

			ntnxMachine = &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
				},
				Spec: infrav1.NutanixMachineSpec{
					VCPUsPerSocket: int32(minVCPUsPerSocket),
					MemorySize:     minMachineMemorySize,
					SystemDiskSize: minMachineSystemDiskSize,
					VCPUSockets:    int32(minVCPUSockets),
				},
			}
			machine = &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "default",
			}}

			ntnxCluster = &infrav1.NutanixCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
				},
				Spec: infrav1.NutanixClusterSpec{
					PrismCentral: &credentialTypes.NutanixPrismEndpoint{
						// Adding port info to override default value (0)
						Port: 9440,
					},
				},
			}

			fdObj = &infrav1.NutanixFailureDomain{
				TypeMeta: metav1.TypeMeta{
					Kind:       infrav1.NutanixFailureDomainKind,
					APIVersion: infrav1.GroupVersion.String(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fd-test",
					Namespace: corev1.NamespaceDefault,
				},
				Spec: infrav1.NutanixFailureDomainSpec{
					PrismElementCluster: infrav1.NutanixResourceIdentifier{
						Type: infrav1.NutanixIdentifierName,
						Name: &r,
					},
					Subnets: []infrav1.NutanixResourceIdentifier{
						{Type: infrav1.NutanixIdentifierName, Name: &r},
					},
				},
			}
		})

		AfterEach(func() {
			// Delete the failure domain object if exists.
			_ = k8sClient.Delete(ctx, fdObj)
		})

		Context("Validate status.failureDomain", func() {
			It("status.failureDomain should not be set if failureDomain is not configured in the owner machine spec", func() {
				mctx := &nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}
				err := reconciler.checkFailureDomainStatus(mctx)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ntnxMachine.Status.FailureDomain).To(BeNil())
			})

			It("status.failureDomain should be set if failureDomain is configured correctly in the owner machine spec", func() {
				// Create the NutanixFailureDomain object and expect creation success
				g.Expect(k8sClient.Create(ctx, fdObj)).To(Succeed())

				machine.Spec.FailureDomain = fdObj.Name
				ntnxMachine.Spec.Cluster = fdObj.Spec.PrismElementCluster
				ntnxMachine.Spec.Subnets = fdObj.Spec.Subnets
				mctx := &nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}
				err := reconciler.checkFailureDomainStatus(mctx)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ntnxMachine.Status.FailureDomain).ToNot(BeNil())
				g.Expect(*ntnxMachine.Status.FailureDomain).To(Equal(fdObj.Name))
			})

			It("should error if failureDomain is configured in the owner machine spec and the failureDomain object not found", func() {
				machine.Spec.FailureDomain = fdObj.Name
				ntnxMachine.Spec.Cluster = fdObj.Spec.PrismElementCluster
				ntnxMachine.Spec.Subnets = fdObj.Spec.Subnets
				mctx := &nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}
				err := reconciler.checkFailureDomainStatus(mctx)
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("failed to fetch the referent failure domain object"))
			})

			It("status.failureDomain should be set when spec cluster and subnets are empty and inherit from the failure domain", func() {
				g.Expect(k8sClient.Create(ctx, fdObj)).To(Succeed())

				machine.Spec.FailureDomain = fdObj.Name
				mctx := &nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}
				err := reconciler.checkFailureDomainStatus(mctx)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ntnxMachine.Status.FailureDomain).ToNot(BeNil())
				g.Expect(*ntnxMachine.Status.FailureDomain).To(Equal(fdObj.Name))
			})

			It("should error if failureDomain is configured in the owner machine spec and cluster configuration is not consistent", func() {
				// Create the NutanixFailureDomain object and expect creation success
				g.Expect(k8sClient.Create(ctx, fdObj)).To(Succeed())

				otherCluster := "other-pe"
				machine.Spec.FailureDomain = fdObj.Name
				ntnxMachine.Spec.Cluster = infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierName,
					Name: &otherCluster,
				}
				ntnxMachine.Spec.Subnets = fdObj.Spec.Subnets
				mctx := &nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}
				err := reconciler.checkFailureDomainStatus(mctx)
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("the NutanixMachine is not consistent with the referenced NutanixFailureDomain"))
			})

			It("should error if failureDomain is configured in the owner machine spec and subnets configuration is not consistent", func() {
				// Create the NutanixFailureDomain object and expect creation success
				g.Expect(k8sClient.Create(ctx, fdObj)).To(Succeed())

				otherSubnet := "other-subnet"
				machine.Spec.FailureDomain = fdObj.Name
				ntnxMachine.Spec.Cluster = fdObj.Spec.PrismElementCluster
				ntnxMachine.Spec.Subnets = []infrav1.NutanixResourceIdentifier{
					{Type: infrav1.NutanixIdentifierName, Name: &otherSubnet},
				}
				mctx := &nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}
				err := reconciler.checkFailureDomainStatus(mctx)
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("the NutanixMachine is not consistent with the referenced NutanixFailureDomain"))
			})
		})

		Context("Reconcile an NutanixMachine", func() {
			It("should not error or requeue the request", func() {
				By("Calling reconcile")
				result, err := reconciler.Reconcile(ctx, ctrl.Request{
					NamespacedName: client.ObjectKey{
						Namespace: ntnxMachine.Namespace,
						Name:      ntnxMachine.Name,
					},
				})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result.RequeueAfter).To(BeZero())
			})
		})

		Context("Validates machine config", func() {
			It("should error if no failure domain is present on machine and no subnets are passed", func() {
				err := reconciler.validateMachineConfig(&nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
				}, nil, nil)
				g.Expect(err).To(HaveOccurred())
			})
			It("should error if no failure domain is present on machine and no cluster name is passed", func() {
				ntnxMachine.Spec.Subnets = []infrav1.NutanixResourceIdentifier{
					{
						Type: infrav1.NutanixIdentifierName,
						Name: &r,
					},
				}
				err := reconciler.validateMachineConfig(&nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
				}, nil, nil)
				g.Expect(err).To(HaveOccurred())
			})
			It("returns no error if valid machine config is passed without failure domain", func() {
				ntnxMachine.Spec.Subnets = []infrav1.NutanixResourceIdentifier{
					{
						Type: infrav1.NutanixIdentifierName,
						Name: &r,
					},
				}
				ntnxMachine.Spec.Cluster = infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierName,
					Name: &r,
				}
				err := reconciler.validateMachineConfig(&nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
				}, nil, nil)
				g.Expect(err).ToNot(HaveOccurred())
			})
			It("returns error if invalid machine config is passed with reference to not-exist failure domain", func() {
				machine.Spec.FailureDomain = r
				err := reconciler.validateMachineConfig(&nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
				}, nil, nil)
				g.Expect(err).To(HaveOccurred())
			})
		})

		Context("Gets the subnet and PE UUIDs", func() {
			It("should error if nil machine context is passed", func() {
				_, _, err := reconciler.GetSubnetAndPEUUIDs(nil, nil, nil)
				g.Expect(err).To(HaveOccurred())
			})
			It("should error if machine has no failure domain and Prism Element info is missing on nutanix machine", func() {
				_, _, err := reconciler.GetSubnetAndPEUUIDs(&nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}, nil, nil)
				g.Expect(err).To(HaveOccurred())
			})
			It("should error if machine has no failure domain and subnet info is missing on nutanix machine", func() {
				ntnxMachine.Spec.Cluster = infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierName,
					Name: &r,
				}
				_, _, err := reconciler.GetSubnetAndPEUUIDs(&nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}, nil, nil)
				g.Expect(err).To(HaveOccurred())
			})
			It("should error if machine has no failure domain and nutanixClient is nil", func() {
				ntnxMachine.Spec.Cluster = infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierName,
					Name: &r,
				}
				ntnxMachine.Spec.Subnets = []infrav1.NutanixResourceIdentifier{
					{
						Type: infrav1.NutanixIdentifierName,
						Name: &r,
					},
				}
				_, _, err := reconciler.GetSubnetAndPEUUIDs(&nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}, nil, nil)
				g.Expect(err).To(HaveOccurred())
			})
		})
		Context("Can get failure domain spec with the legacy failure domain configuration", func() {
			It("returns a valid failure domain if the legacy failure domains are used", func() {
				ntnxCluster.Spec.FailureDomains = []infrav1.NutanixFailureDomainConfig{ //nolint:staticcheck // this is a test
					{
						Name:    "failure-domain",
						Cluster: fdObj.Spec.PrismElementCluster,
						Subnets: fdObj.Spec.Subnets,
					},
				}
				machine.Spec.FailureDomain = "failure-domain"
				fd, err := reconciler.getFailureDomainSpec(&nctx.MachineContext{
					Context:        ctx,
					NutanixMachine: ntnxMachine,
					Machine:        machine,
					NutanixCluster: ntnxCluster,
				}, "failure-domain")
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(fd).ToNot(BeNil())
			})
		})
	})
}

func TestNutanixMachineReconciler_SetupWithManager(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	log := ctrl.Log.WithName("controller")
	scheme := runtime.NewScheme()
	err := infrav1.AddToScheme(scheme)
	require.NoError(t, err)
	err = capiv1beta2.AddToScheme(scheme)
	require.NoError(t, err)

	cache := mockctlclient.NewMockCache(mockCtrl)

	mgr := mockctlclient.NewMockManager(mockCtrl)
	mgr.EXPECT().GetCache().Return(cache).AnyTimes()
	mgr.EXPECT().GetScheme().Return(scheme).AnyTimes()
	mgr.EXPECT().GetAPIReader().Return(nil).AnyTimes()
	mgr.EXPECT().GetControllerOptions().Return(config.Controller{MaxConcurrentReconciles: 1}).AnyTimes()
	mgr.EXPECT().GetLogger().Return(log).AnyTimes()
	mgr.EXPECT().Add(gomock.Any()).Return(nil).AnyTimes()

	restScope := mockmeta.NewMockRESTScope(mockCtrl)
	restScope.EXPECT().Name().Return(meta.RESTScopeNameNamespace).AnyTimes()

	restMapper := mockmeta.NewMockRESTMapper(mockCtrl)
	restMapper.EXPECT().RESTMapping(gomock.Any()).Return(&meta.RESTMapping{Scope: restScope}, nil).AnyTimes()

	mockClient := mockctlclient.NewMockClient(mockCtrl)
	mockClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockClient.EXPECT().RESTMapper().Return(restMapper).AnyTimes()
	mgr.EXPECT().GetAPIReader().Return(mockClient).AnyTimes()

	reconciler := &NutanixMachineReconciler{
		Client: mockClient,
		Scheme: scheme,
		controllerConfig: &ControllerConfig{
			MaxConcurrentReconciles: 1,
			SkipNameValidation:      true, // Enable for tests
		},
	}

	err = reconciler.SetupWithManager(ctx, mgr)
	assert.NoError(t, err)
}

func TestNutanixMachineReconciler_SetupWithManager_BuildError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	log := ctrl.Log.WithName("controller")
	scheme := runtime.NewScheme()
	err := infrav1.AddToScheme(scheme)
	require.NoError(t, err)
	err = capiv1beta2.AddToScheme(scheme)
	require.NoError(t, err)

	cache := mockctlclient.NewMockCache(mockCtrl)

	mgr := mockctlclient.NewMockManager(mockCtrl)
	mgr.EXPECT().GetCache().Return(cache).AnyTimes()
	mgr.EXPECT().GetScheme().Return(scheme).AnyTimes()
	mgr.EXPECT().GetAPIReader().Return(nil).AnyTimes()
	mgr.EXPECT().GetControllerOptions().Return(config.Controller{MaxConcurrentReconciles: 1}).AnyTimes()
	mgr.EXPECT().GetLogger().Return(log).AnyTimes()
	mgr.EXPECT().Add(gomock.Any()).Return(errors.New("error")).AnyTimes()

	restScope := mockmeta.NewMockRESTScope(mockCtrl)
	restScope.EXPECT().Name().Return(meta.RESTScopeNameNamespace).AnyTimes()

	restMapper := mockmeta.NewMockRESTMapper(mockCtrl)
	restMapper.EXPECT().RESTMapping(gomock.Any()).Return(&meta.RESTMapping{Scope: restScope}, nil).AnyTimes()

	mockClient := mockctlclient.NewMockClient(mockCtrl)
	mockClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockClient.EXPECT().RESTMapper().Return(restMapper).AnyTimes()
	mgr.EXPECT().GetAPIReader().Return(mockClient).AnyTimes()

	reconciler := &NutanixMachineReconciler{
		Client: mockClient,
		Scheme: scheme,
		controllerConfig: &ControllerConfig{
			MaxConcurrentReconciles: 1,
		},
	}

	err = reconciler.SetupWithManager(ctx, mgr)
	assert.Error(t, err)
}

func TestNutanixMachineReconciler_SetupWithManager_ClusterToTypedObjectsMapperError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	ctx := context.Background()
	log := ctrl.Log.WithName("controller")
	scheme := runtime.NewScheme()
	err := infrav1.AddToScheme(scheme)
	require.NoError(t, err)
	err = capiv1beta2.AddToScheme(scheme)
	require.NoError(t, err)

	cache := mockctlclient.NewMockCache(mockCtrl)

	mgr := mockctlclient.NewMockManager(mockCtrl)
	mgr.EXPECT().GetCache().Return(cache).AnyTimes()
	mgr.EXPECT().GetScheme().Return(scheme).AnyTimes()
	mgr.EXPECT().GetAPIReader().Return(nil).AnyTimes()
	mgr.EXPECT().GetControllerOptions().Return(config.Controller{MaxConcurrentReconciles: 1}).AnyTimes()
	mgr.EXPECT().GetLogger().Return(log).AnyTimes()
	mgr.EXPECT().Add(gomock.Any()).Return(nil).AnyTimes()

	restScope := mockmeta.NewMockRESTScope(mockCtrl)
	restScope.EXPECT().Name().Return(meta.RESTScopeName("")).AnyTimes()

	restMapper := mockmeta.NewMockRESTMapper(mockCtrl)
	restMapper.EXPECT().RESTMapping(gomock.Any()).Return(&meta.RESTMapping{Scope: restScope}, nil).AnyTimes()

	mockClient := mockctlclient.NewMockClient(mockCtrl)
	mockClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockClient.EXPECT().RESTMapper().Return(restMapper).AnyTimes()
	mgr.EXPECT().GetAPIReader().Return(mockClient).AnyTimes()

	reconciler := &NutanixMachineReconciler{
		Client: mockClient,
		Scheme: scheme,
		controllerConfig: &ControllerConfig{
			MaxConcurrentReconciles: 1,
		},
	}

	err = reconciler.SetupWithManager(ctx, mgr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create mapper for Cluster to NutanixMachine")
}

func TestNutanixMachineValidateDataDisks(t *testing.T) {
	testCases := []struct {
		name        string
		dataDisks   func() []infrav1.NutanixMachineVMDisk
		description string
		stepDesc    string
		errCheck    func(*WithT, error)
	}{
		{
			name: "noErrors",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
				}
			},
			description: "Verify an correct NutanixMachine",
			stepDesc:    "should not error on validation",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).ToNot(HaveOccurred())
			},
		},
		{
			name: "sizeError",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("0Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
				}
			},
			description: "Verify NutanixMachine with data disk size error",
			stepDesc:    "should error on validation due to disk size",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("minimum data disk size"))
			},
		},
		{
			name: "dataSourceUUIDError",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
						DataSource: &infrav1.NutanixResourceIdentifier{
							Type: infrav1.NutanixIdentifierUUID,
							Name: ptr.To("data-source-name"),
						},
					},
				}
			},
			description: "Verify NutanixMachine with data disk data source UUID error",
			stepDesc:    "should error on validation due to data source UUID",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("UUID is required for data disk with UUID source"))
			},
		},
		{
			name: "dataSourceNameError",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
						DataSource: &infrav1.NutanixResourceIdentifier{
							Type: infrav1.NutanixIdentifierName,
							UUID: ptr.To("f47ac10b-58cc-4372-a567-0e02b2c3d479"),
						},
					},
				}
			},
			description: "Verify NutanixMachine with data disk data source name error",
			stepDesc:    "should error on validation due to data source name",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("name is required for data disk with name source"))
			},
		},
		{
			name: "storageContainerIDErrorWrongUUID",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("not-an-uuid"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
				}
			},
			description: "Verify NutanixMachine with data disk storage container ID error",
			stepDesc:    "should error on validation due to storage container ID",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("invalid UUID for storage container in data disk"))
			},
		},
		{
			name: "storageContainerIDErrorEmptyID",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To(""),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
				}
			},
			description: "Verify NutanixMachine with data disk storage container ID error",
			stepDesc:    "should error on validation due to storage container ID",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("invalid UUID for storage container in data disk"))
			},
		},
		{
			name: "dataDiskErrorWrongDiskMode",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: "not-standard",
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
				}
			},
			description: "Verify NutanixMachine with data disk disk mode error",
			stepDesc:    "should error on validation due to disk mode",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("invalid disk mode not-standard for data disk"))
			},
		},
		{
			name: "dataDiskErrorWrongDeviceType",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  "not-disk",
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
				}
			},
			description: "Verify NutanixMachine with data disk device type error",
			stepDesc:    "should error on validation due to device type",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("invalid device type not-disk for data disk"))
			},
		},
		{
			name: "dataDiskErrorWrongAdapterType",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: "not-scsi",
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
				}
			},
			description: "Verify NutanixMachine with data disk adapter type error",
			stepDesc:    "should error on validation due to adapter type",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("invalid adapter type not-scsi for data disk"))
			},
		},
		{
			name: "dataDiskErrorWrongDeviceIndex",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
							DeviceIndex: -1,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
				}
			},
			description: "Verify NutanixMachine with data disk device index error",
			stepDesc:    "should error on validation due to device index",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("invalid device index -1 for data disk"))
			},
		},
		{
			name: "dataDiskErrorDuplicateDeviceIndex",
			dataDisks: func() []infrav1.NutanixMachineVMDisk {
				return []infrav1.NutanixMachineVMDisk{
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
							DeviceIndex: 10,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
					{
						DiskSize: resource.MustParse("20Gi"),
						DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
							DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
							AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
							DeviceIndex: 10,
						},
						StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
							DiskMode: infrav1.NutanixMachineDiskModeStandard,
							StorageContainer: &infrav1.NutanixResourceIdentifier{
								UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
								Type: infrav1.NutanixIdentifierUUID,
							},
						},
					},
				}
			},
			description: "Verify NutanixMachine with duplicate data disk device index error",
			stepDesc:    "should error on validation due to duplicate device index",
			errCheck: func(g *WithT, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("index '10' is already in use"))
				g.Expect(services.IsTerminalError(err)).To(BeTrue())
				g.Expect(isRetryableAPIError(err)).To(BeFalse())
			},
		},
	}

	for _, testCase := range testCases {
		g := NewWithT(t)

		Describe("NutanixMachineValidateDataDisks", func() {
			var (
				reconciler  *NutanixMachineReconciler
				ctx         context.Context
				ntnxMachine *infrav1.NutanixMachine
				machine     *capiv1beta2.Machine
				ntnxCluster *infrav1.NutanixCluster
				dataDisks   func() []infrav1.NutanixMachineVMDisk
			)

			BeforeEach(func() {
				ctx = context.Background()

				reconciler = &NutanixMachineReconciler{
					Client: k8sClient,
					Scheme: runtime.NewScheme(),
				}

				ntnxMachine = &infrav1.NutanixMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "default",
					},
					Spec: infrav1.NutanixMachineSpec{
						Image: &infrav1.NutanixResourceIdentifier{
							Type: infrav1.NutanixIdentifierName,
							Name: ptr.To("image"),
						},
						VCPUsPerSocket: int32(minVCPUsPerSocket),
						MemorySize:     minMachineMemorySize,
						SystemDiskSize: minMachineSystemDiskSize,
						VCPUSockets:    int32(minVCPUSockets),
						DataDisks:      dataDisks(),
						Subnets: []infrav1.NutanixResourceIdentifier{
							{
								Type: infrav1.NutanixIdentifierName,
								Name: ptr.To("blabla"),
							},
						},
						Cluster: infrav1.NutanixResourceIdentifier{
							Type: infrav1.NutanixIdentifierName,
							Name: ptr.To("PE1"),
						},
					},
				}

				machine = &capiv1beta2.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "default",
						Labels: map[string]string{
							"cluster.x-k8s.io/cluster-name": "test",
						},
					},
					Spec: capiv1beta2.MachineSpec{
						ClusterName: "test",
					},
				}

				ntnxCluster = &infrav1.NutanixCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "default",
					},
					Spec: infrav1.NutanixClusterSpec{
						PrismCentral: &credentialTypes.NutanixPrismEndpoint{
							Address: "prism.central.ntnx",
							Port:    9440,
							CredentialRef: &credentialTypes.NutanixCredentialReference{
								Kind:      credentialTypes.SecretKind,
								Name:      "test",
								Namespace: "default",
							},
						},
					},
				}
			})

			Context(testCase.description, func() {
				dataDisks = testCase.dataDisks

				It(testCase.stepDesc, func() {
					By("Validating machine config")
					err := reconciler.validateMachineConfig(&nctx.MachineContext{
						Context:        ctx,
						NutanixMachine: ntnxMachine,
						Machine:        machine,
						NutanixCluster: ntnxCluster,
					}, nil, nil)
					testCase.errCheck(g, err)
				})
			})
		})
	}
}

type FilterMatcher struct {
	ContainsExtId string
}

func (m FilterMatcher) Matches(actual any) bool {
	// gomock probes variadic args both element-by-element and as the full slice;
	// only the []converged.ODataOption form is meaningful here.
	actualODataOptions, ok := actual.([]converged.ODataOption)
	if !ok {
		return false
	}

	v4ODataOptions, err := v4Converged.OptsToV4ODataParams(actualODataOptions...)
	if err != nil {
		return false
	}

	if v4ODataOptions.Filter == nil {
		return false
	}

	return strings.Contains(*v4ODataOptions.Filter, m.ContainsExtId)
}

func (m FilterMatcher) String() string {
	return fmt.Sprintf("filter contains %s", m.ContainsExtId)
}

func TestNutanixClusterReconcilerGetDiskList(t *testing.T) {
	defaultSystemImage := &imageModels.Image{
		ExtId: ptr.To("f47ac10b-58cc-4372-a567-0e02b2c3d479"),
		Name:  ptr.To("system_image"),
	}

	defaultBootstrapImage := &imageModels.Image{
		ExtId: ptr.To("8c0c9436-f85e-49f4-ac00-782dbfb3c8f7"),
		Name:  ptr.To("bootstrap_image"),
	}

	defaultNtnxMachine := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: infrav1.NutanixMachineSpec{
			Image: &infrav1.NutanixResourceIdentifier{
				Type: infrav1.NutanixIdentifierUUID,
				UUID: ptr.To("f47ac10b-58cc-4372-a567-0e02b2c3d479"),
			},
			VCPUsPerSocket: int32(minVCPUsPerSocket),
			MemorySize:     minMachineMemorySize,
			SystemDiskSize: minMachineSystemDiskSize,
			VCPUSockets:    int32(minVCPUSockets),
			DataDisks: []infrav1.NutanixMachineVMDisk{
				{
					DiskSize: resource.MustParse("20Gi"),
					DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
						DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
						AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
					},
					StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
						DiskMode: infrav1.NutanixMachineDiskModeStandard,
						StorageContainer: &infrav1.NutanixResourceIdentifier{
							UUID: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
							Type: infrav1.NutanixIdentifierUUID,
						},
					},
				},
			},
			Subnets: []infrav1.NutanixResourceIdentifier{
				{
					Type: infrav1.NutanixIdentifierName,
					Name: ptr.To("subnet1"),
				},
			},
			Cluster: infrav1.NutanixResourceIdentifier{
				Type: infrav1.NutanixIdentifierUUID,
				UUID: ptr.To("00062e56-b9ac-7253-1946-7cc25586eeee"),
			},
			BootstrapRef: &corev1.ObjectReference{
				Kind: infrav1.NutanixMachineBootstrapRefKindImage,
				Name: "bootstrap_image",
			},
		},
	}

	defaultMachine := &capiv1beta2.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels: map[string]string{
				"cluster.x-k8s.io/cluster-name": "test",
			},
		},
		Spec: capiv1beta2.MachineSpec{
			ClusterName: "test",
		},
	}

	defaultNtnxCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Spec: infrav1.NutanixClusterSpec{
			PrismCentral: &credentialTypes.NutanixPrismEndpoint{
				Address: "prism.central.ntnx",
				Port:    9440,
				CredentialRef: &credentialTypes.NutanixCredentialReference{
					Kind:      credentialTypes.SecretKind,
					Name:      "test",
					Namespace: "default",
				},
			},
		},
	}

	tt := []struct {
		name          string
		fixtures      func(*gomock.Controller) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *infrav1.NutanixCluster, *v4Converged.Client)
		resourceGroup *projectModels.ResourceGroup
		wantDisksLen  int
		wantErr       bool
	}{
		{
			name:         "return get disk list",
			wantDisksLen: 3,
			fixtures: func(mockCtrl *gomock.Controller) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *infrav1.NutanixCluster, *v4Converged.Client) {
				convergedClientMock := NewMockConvergedClient(mockCtrl)
				convergedClientMock.MockImages.EXPECT().Get(gomock.Any(), *defaultSystemImage.ExtId).Return(defaultSystemImage, nil).MinTimes(1)
				convergedClientMock.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
					[]imageModels.Image{
						*defaultSystemImage,
						*defaultBootstrapImage,
					}, nil).MinTimes(1)
				convergedClientMock.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).MinTimes(1)

				convergedClientMock.MockStorageContainers.EXPECT().List(gomock.Any(), gomock.Any()).Return([]clustermgmtconfig.StorageContainer{
					{
						ContainerExtId: ptr.To("06b1ce03-f384-4488-9ba1-ae17ebcf1f91"),
						ClusterExtId:   ptr.To("00062e56-b9ac-7253-1946-7cc25586eeee"),
					},
				}, nil)

				return defaultNtnxMachine, defaultMachine, defaultNtnxCluster, convergedClientMock.Client
			},
		},
		{
			name:          "return get disk list resolving the storage container via the project resource group",
			wantDisksLen:  3,
			resourceGroup: &projectModels.ResourceGroup{ExtId: ptr.To("rg-uuid")},
			fixtures: func(mockCtrl *gomock.Controller) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *infrav1.NutanixCluster, *v4Converged.Client) {
				convergedClientMock := NewMockConvergedClient(mockCtrl)
				convergedClientMock.MockImages.EXPECT().Get(gomock.Any(), *defaultSystemImage.ExtId).Return(defaultSystemImage, nil).MinTimes(1)
				convergedClientMock.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
					[]imageModels.Image{
						*defaultSystemImage,
						*defaultBootstrapImage,
					}, nil).MinTimes(1)
				convergedClientMock.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).MinTimes(1)

				// With a resource group the storage container must be resolved from the
				// project's resource group (constrained to the machine's PE) instead of
				// the cluster-wide StorageContainers.List API.
				convergedClientMock.MockResourceGroups.EXPECT().ListStorageContainers(gomock.Any(), "rg-uuid").Return(
					[]converged.StorageContainerInfo{
						{
							ExtId: "06b1ce03-f384-4488-9ba1-ae17ebcf1f91",
							Name:  "data-container",
							PrismElement: converged.PrismElementInfo{
								ExtId: "00062e56-b9ac-7253-1946-7cc25586eeee",
								Name:  "pe_cluster",
							},
						},
					}, nil)

				return defaultNtnxMachine, defaultMachine, defaultNtnxCluster, convergedClientMock.Client
			},
		},
		{
			name:          "return an error if the storage container is not authorized in the project resource group",
			wantErr:       true,
			resourceGroup: &projectModels.ResourceGroup{ExtId: ptr.To("rg-uuid")},
			fixtures: func(mockCtrl *gomock.Controller) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *infrav1.NutanixCluster, *v4Converged.Client) {
				convergedClientMock := NewMockConvergedClient(mockCtrl)
				convergedClientMock.MockImages.EXPECT().Get(gomock.Any(), *defaultSystemImage.ExtId).Return(defaultSystemImage, nil).MinTimes(1)
				convergedClientMock.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
					[]imageModels.Image{
						*defaultSystemImage,
						*defaultBootstrapImage,
					}, nil).MinTimes(1)
				convergedClientMock.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).MinTimes(1)

				// The resource group contains the storage container but on a different PE
				// than the machine's, so it must be treated as not authorized.
				convergedClientMock.MockResourceGroups.EXPECT().ListStorageContainers(gomock.Any(), "rg-uuid").Return(
					[]converged.StorageContainerInfo{
						{
							ExtId: "06b1ce03-f384-4488-9ba1-ae17ebcf1f91",
							Name:  "data-container",
							PrismElement: converged.PrismElementInfo{
								ExtId: "11111111-1111-1111-1111-111111111111",
								Name:  "other_pe",
							},
						},
					}, nil)

				return defaultNtnxMachine, defaultMachine, defaultNtnxCluster, convergedClientMock.Client
			},
		},
		{
			name:    "return an error if the bootstrap disk is not found",
			wantErr: true,
			fixtures: func(mockCtrl *gomock.Controller) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *infrav1.NutanixCluster, *v4Converged.Client) {
				convergedClientMock := NewMockConvergedClient(mockCtrl)
				convergedClientMock.MockImages.EXPECT().Get(gomock.Any(), *defaultSystemImage.ExtId).Return(defaultSystemImage, nil).MinTimes(1)
				convergedClientMock.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
					[]imageModels.Image{
						*defaultSystemImage,
					}, nil).MinTimes(1)
				convergedClientMock.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).MinTimes(1)

				return defaultNtnxMachine, defaultMachine, defaultNtnxCluster, convergedClientMock.Client
			},
		},
		{
			name:    "return an error if the system disk is not found",
			wantErr: true,
			fixtures: func(mockCtrl *gomock.Controller) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *infrav1.NutanixCluster, *v4Converged.Client) {
				errorMessage := `Error getting image: failed to get image: API call failed: {"data":{"error":[{"$reserved":{"$fv":"v4.r1"},"$objectType":"vmm.v4.error.AppMessage","message":"Failed to perform the operation as the backend service could not find the entity.","severity":"ERROR","code":"VMM-20005","locale":"en_US"}],"$reserved":{"$fv":"v4.r1"},"$objectType":"vmm.v4.error.ErrorResponse"},"$reserved":{"$fv":"v4.r1"},"$objectType":"vmm.v4.content.GetImageApiResponse"}`
				convergedClientMock := NewMockConvergedClient(mockCtrl)
				convergedClientMock.MockImages.EXPECT().Get(gomock.Any(), *defaultSystemImage.ExtId).Return(
					nil,
					errors.New(errorMessage),
				).MinTimes(1)

				return defaultNtnxMachine, defaultMachine, defaultNtnxCluster, convergedClientMock.Client
			},
		},
		{
			name:    "return an error if the system disk is marked for deletion",
			wantErr: true,
			fixtures: func(mockCtrl *gomock.Controller) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *infrav1.NutanixCluster, *v4Converged.Client) {
				systemImage := &imageModels.Image{
					ExtId: ptr.To("f47ac10b-58cc-4372-a567-0e02b2c3d479"),
					Name:  ptr.To("system_image"),
				}

				convergedClientMock := NewMockConvergedClient(mockCtrl)
				convergedClientMock.MockImages.EXPECT().Get(gomock.Any(), *systemImage.ExtId).Return(systemImage, nil).MinTimes(1)
				runningStatus := prismModels.TASKSTATUS_RUNNING
				convergedClientMock.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(
					[]prismModels.Task{
						{
							ExtId:     ptr.To(uuid.New().String()),
							Operation: ptr.To("kImageDelete"),
							Status:    &runningStatus,
							EntitiesAffected: []prismModels.EntityReference{
								{
									ExtId: systemImage.ExtId,
								},
							},
						},
					},
					nil,
				).MinTimes(1)

				return defaultNtnxMachine, defaultMachine, defaultNtnxCluster, convergedClientMock.Client
			},
		},
		{
			name:    "return an error if the bootstrap disk is marked for deletion",
			wantErr: true,
			fixtures: func(mockCtrl *gomock.Controller) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *infrav1.NutanixCluster, *v4Converged.Client) {
				convergedClientMock := NewMockConvergedClient(mockCtrl)
				convergedClientMock.MockImages.EXPECT().Get(gomock.Any(), *defaultSystemImage.ExtId).Return(defaultSystemImage, nil).MinTimes(1)
				convergedClientMock.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
					[]imageModels.Image{
						*defaultSystemImage,
						*defaultBootstrapImage,
					}, nil).MinTimes(1)
				queuedStatus := prismModels.TASKSTATUS_QUEUED

				convergedClientMock.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: *defaultSystemImage.ExtId}).Return(
					[]prismModels.Task{}, nil).MinTimes(1)

				convergedClientMock.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: *defaultBootstrapImage.ExtId}).Return(
					[]prismModels.Task{
						{
							ExtId:     ptr.To(uuid.New().String()),
							Operation: ptr.To("kImageDelete"),
							Status:    &queuedStatus,
							EntitiesAffected: []prismModels.EntityReference{
								{
									ExtId: defaultBootstrapImage.ExtId,
								},
							},
						},
					},
					nil,
				).MinTimes(1)

				return defaultNtnxMachine, defaultMachine, defaultNtnxCluster, convergedClientMock.Client
			},
		},
		{
			// Regression test: BootstrapRef is nil for part of the reconcile window (it's
			// populated later in Reconcile, not guaranteed set by the time getOrCreateVM's
			// disk-building runs), and getDiskList used to dereference it unconditionally,
			// panicking with a nil pointer dereference instead of just skipping the
			// image-bootstrap cdrom branch.
			name:         "does not panic when BootstrapRef is nil",
			wantDisksLen: 1,
			fixtures: func(mockCtrl *gomock.Controller) (*infrav1.NutanixMachine, *capiv1beta2.Machine, *infrav1.NutanixCluster, *v4Converged.Client) {
				ntnxMachine := defaultNtnxMachine.DeepCopy()
				ntnxMachine.Spec.BootstrapRef = nil
				ntnxMachine.Spec.DataDisks = nil

				convergedClientMock := NewMockConvergedClient(mockCtrl)
				convergedClientMock.MockImages.EXPECT().Get(gomock.Any(), *defaultSystemImage.ExtId).Return(defaultSystemImage, nil).MinTimes(1)
				convergedClientMock.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).MinTimes(1)

				return ntnxMachine, defaultMachine, defaultNtnxCluster, convergedClientMock.Client
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			ntnxMachine, machine, ntnxCluster, convergedClient := tc.fixtures(mockCtrl)

			testProjectExtID := "test-project-ext-id"
			disks, cdRoms, err := getDiskList(&nctx.MachineContext{
				Context:         context.Background(),
				NutanixMachine:  ntnxMachine,
				Machine:         machine,
				NutanixCluster:  ntnxCluster,
				ConvergedClient: convergedClient,
			}, *ntnxMachine.Spec.Cluster.UUID, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, tc.resourceGroup)

			if tc.wantErr != (err != nil) {
				t.Fatal("got unexpected error: ", err)
			}

			if tc.wantDisksLen != len(disks)+len(cdRoms) {
				t.Fatalf("expected %d disks, got %d", tc.wantDisksLen, len(disks)+len(cdRoms))
			}
		})
	}
}

func TestNutanixMachineReconciler_ConvergedClient(t *testing.T) {
	t.Run("should handle converged client initialization failure", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "default",
			},
			Spec: infrav1.NutanixClusterSpec{
				PrismCentral: &credentialTypes.NutanixPrismEndpoint{
					Address: "prismcentral.nutanix.com",
					Port:    9440,
					CredentialRef: &credentialTypes.NutanixCredentialReference{
						Kind:      credentialTypes.SecretKind,
						Name:      "test-credential",
						Namespace: "test-ns",
					},
				},
			},
		}

		secretInformer := mockk8sclient.NewMockSecretInformer(ctrl)
		mapInformer := mockk8sclient.NewMockConfigMapInformer(ctrl)

		// Mock the secret lister to return an error
		secretNamespaceLister := mockk8sclient.NewMockSecretNamespaceLister(ctrl)
		secretNamespaceLister.EXPECT().Get("test-credential").Return(nil, errors.New("secret not found"))
		secretLister := mockk8sclient.NewMockSecretLister(ctrl)
		secretLister.EXPECT().Secrets("test-ns").Return(secretNamespaceLister)
		secretInformer.EXPECT().Lister().Return(secretLister)

		// Test the converged client function directly
		_, err := getPrismCentralConvergedV4ClientForCluster(ctx, ntnxCluster, secretInformer, mapInformer)
		assert.Error(t, err)
	})

	t.Run("should successfully initialize converged client", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "default",
			},
			Spec: infrav1.NutanixClusterSpec{
				PrismCentral: &credentialTypes.NutanixPrismEndpoint{
					Address: "prismcentral.nutanix.com",
					Port:    9440,
					CredentialRef: &credentialTypes.NutanixCredentialReference{
						Kind:      credentialTypes.SecretKind,
						Name:      "test-credential",
						Namespace: "test-ns",
					},
				},
			},
		}

		secretInformer := mockk8sclient.NewMockSecretInformer(ctrl)
		mapInformer := mockk8sclient.NewMockConfigMapInformer(ctrl)

		// Mock the secret lister to return valid credentials
		creds := []credentialTypes.Credential{
			{
				Type: credentialTypes.BasicAuthCredentialType,
				Data: []byte(`{"prismCentral":{"username":"user","password":"password"}}`),
			},
		}
		credsMarshal, err := json.Marshal(creds)
		require.NoError(t, err)

		secret := &corev1.Secret{
			Data: map[string][]byte{
				credentialTypes.KeyName: credsMarshal,
			},
		}

		secretNamespaceLister := mockk8sclient.NewMockSecretNamespaceLister(ctrl)
		secretNamespaceLister.EXPECT().Get("test-credential").Return(secret, nil)
		secretLister := mockk8sclient.NewMockSecretLister(ctrl)
		secretLister.EXPECT().Secrets("test-ns").Return(secretNamespaceLister)
		secretInformer.EXPECT().Lister().Return(secretLister)

		// Test the converged client function directly
		client, err := getPrismCentralConvergedV4ClientForCluster(ctx, ntnxCluster, secretInformer, mapInformer)
		assert.NoError(t, err)
		assert.NotNil(t, client)
	})

	t.Run("should handle converged client initialization with malformed credentials", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "default",
			},
			Spec: infrav1.NutanixClusterSpec{
				PrismCentral: &credentialTypes.NutanixPrismEndpoint{
					Address: "prismcentral.nutanix.com",
					Port:    9440,
					CredentialRef: &credentialTypes.NutanixCredentialReference{
						Kind:      credentialTypes.SecretKind,
						Name:      "test-credential",
						Namespace: "test-ns",
					},
				},
			},
		}

		secretInformer := mockk8sclient.NewMockSecretInformer(ctrl)
		mapInformer := mockk8sclient.NewMockConfigMapInformer(ctrl)

		// Mock the secret lister to return malformed credentials
		creds := []credentialTypes.Credential{
			{
				Type: credentialTypes.BasicAuthCredentialType,
				Data: []byte(`{"prismCentral":{"username":"user"}}`), // Missing password
			},
		}
		credsMarshal, err := json.Marshal(creds)
		require.NoError(t, err)

		secret := &corev1.Secret{
			Data: map[string][]byte{
				credentialTypes.KeyName: credsMarshal,
			},
		}

		secretNamespaceLister := mockk8sclient.NewMockSecretNamespaceLister(ctrl)
		secretNamespaceLister.EXPECT().Get("test-credential").Return(secret, nil)
		secretLister := mockk8sclient.NewMockSecretLister(ctrl)
		secretLister.EXPECT().Secrets("test-ns").Return(secretNamespaceLister)
		secretInformer.EXPECT().Lister().Return(secretLister)

		// Test the converged client function directly
		_, err = getPrismCentralConvergedV4ClientForCluster(ctx, ntnxCluster, secretInformer, mapInformer)
		assert.Error(t, err)
	})
}

func TestNutanixMachineReconciler_ConvergedClientIntegration(t *testing.T) {
	t.Run("should handle converged client initialization in reconcile flow", func(t *testing.T) {
		// This test verifies that the converged client is properly initialized
		// in the reconcile flow by testing the function directly
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
			Spec: infrav1.NutanixClusterSpec{
				PrismCentral: &credentialTypes.NutanixPrismEndpoint{
					Address: "prismcentral.nutanix.com",
					Port:    9440,
					CredentialRef: &credentialTypes.NutanixCredentialReference{
						Kind:      credentialTypes.SecretKind,
						Name:      "test-credential",
						Namespace: "test-ns",
					},
				},
			},
		}

		// Create mock informers
		secretInformer := mockk8sclient.NewMockSecretInformer(ctrl)
		mapInformer := mockk8sclient.NewMockConfigMapInformer(ctrl)

		// Mock the secret lister to return valid credentials
		creds := []credentialTypes.Credential{
			{
				Type: credentialTypes.BasicAuthCredentialType,
				Data: []byte(`{"prismCentral":{"username":"user","password":"password"}}`),
			},
		}
		credsMarshal, err := json.Marshal(creds)
		require.NoError(t, err)

		secret := &corev1.Secret{
			Data: map[string][]byte{
				credentialTypes.KeyName: credsMarshal,
			},
		}

		secretNamespaceLister := mockk8sclient.NewMockSecretNamespaceLister(ctrl)
		secretNamespaceLister.EXPECT().Get("test-credential").Return(secret, nil)
		secretLister := mockk8sclient.NewMockSecretLister(ctrl)
		secretLister.EXPECT().Secrets("test-ns").Return(secretNamespaceLister)
		secretInformer.EXPECT().Lister().Return(secretLister)

		// Test the converged client function directly
		client, err := getPrismCentralConvergedV4ClientForCluster(ctx, ntnxCluster, secretInformer, mapInformer)
		assert.NoError(t, err)
		assert.NotNil(t, client)
	})

	t.Run("should handle converged client initialization failure in reconcile flow", func(t *testing.T) {
		// This test verifies that converged client initialization failures
		// are properly handled in the reconcile flow
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
			Spec: infrav1.NutanixClusterSpec{
				PrismCentral: &credentialTypes.NutanixPrismEndpoint{
					Address: "prismcentral.nutanix.com",
					Port:    9440,
					CredentialRef: &credentialTypes.NutanixCredentialReference{
						Kind:      credentialTypes.SecretKind,
						Name:      "test-credential",
						Namespace: "test-ns",
					},
				},
			},
		}

		// Create mock informers
		secretInformer := mockk8sclient.NewMockSecretInformer(ctrl)
		mapInformer := mockk8sclient.NewMockConfigMapInformer(ctrl)

		// Mock the secret lister to return an error
		secretNamespaceLister := mockk8sclient.NewMockSecretNamespaceLister(ctrl)
		secretNamespaceLister.EXPECT().Get("test-credential").Return(nil, errors.New("secret not found"))
		secretLister := mockk8sclient.NewMockSecretLister(ctrl)
		secretLister.EXPECT().Secrets("test-ns").Return(secretNamespaceLister)
		secretInformer.EXPECT().Lister().Return(secretLister)

		// Test the converged client function directly
		_, err := getPrismCentralConvergedV4ClientForCluster(ctx, ntnxCluster, secretInformer, mapInformer)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "secret not found")
	})
}

func TestGetSystemDisk(t *testing.T) {
	t.Run("should successfully get system disk with ImageLookup", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		k8sVersion := "v1.31.4"
		baseOS := "ubuntu"
		imageTemplate := "capx-{{.BaseOS}}-{{.K8sVersion}}"
		expectedImageName := "capx-ubuntu-1.31.4"

		// Create NutanixMachine with ImageLookup
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ImageLookup: &infrav1.NutanixImageLookup{
					BaseOS: baseOS,
					Format: &imageTemplate,
				},
				SystemDiskSize: resource.MustParse("40Gi"),
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: k8sVersion,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock converged client
		mockConvergedClient := NewMockConvergedClient(ctrl)
		expectedImage := &imageModels.Image{
			ExtId: ptr.To("f47ac10b-58cc-4372-a567-0e02b2c3d479"),
			Name:  ptr.To(expectedImageName),
		}

		// Mock GetImageByLookup to return the expected image
		mockConvergedClient.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
			[]imageModels.Image{*expectedImage}, nil,
		)

		// Mock ImageMarkedForDeletion to return false
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(
			[]prismModels.Task{}, nil,
		)

		// Create machine context
		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Test getSystemDisk
		systemDisk, err := getSystemDisk(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")})

		// Verify results
		assert.NoError(t, err)
		assert.NotNil(t, systemDisk)

		vmDiskIntf := systemDisk.GetBackingInfo()
		assert.NotNil(t, vmDiskIntf)
		vmDisk, ok := vmDiskIntf.(vmmModels.VmDisk)
		assert.Equal(t, true, ok)
		assert.Equal(t, int64(2*21474836480), *vmDisk.DiskSizeBytes)

		imageIntf := vmDisk.DataSource.GetReference()
		assert.NotNil(t, imageIntf)
		imageRef, ok := imageIntf.(vmmModels.ImageReference)
		assert.Equal(t, true, ok)

		assert.Equal(t, *expectedImage.ExtId, *imageRef.ImageExtId)
	})

	t.Run("should handle ImageLookup with GetImageByLookup failure", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		k8sVersion := "v1.31.4"
		baseOS := "ubuntu"
		imageTemplate := "capx-{{.BaseOS}}-{{.K8sVersion}}"

		// Create NutanixMachine with ImageLookup
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ImageLookup: &infrav1.NutanixImageLookup{
					BaseOS: baseOS,
					Format: &imageTemplate,
				},
				SystemDiskSize: resource.MustParse("40Gi"),
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: k8sVersion,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock converged client
		mockConvergedClient := NewMockConvergedClient(ctrl)

		// Mock GetImageByLookup to return an error
		mockConvergedClient.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
			nil, errors.New("failed to find image"),
		)

		// Create machine context
		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Test getSystemDisk
		systemDisk, err := getSystemDisk(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")})

		// Verify results
		assert.Error(t, err)
		assert.Nil(t, systemDisk)
		assert.Contains(t, err.Error(), "failed to find image")
	})

	t.Run("should handle ImageLookup with image marked for deletion", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		k8sVersion := "v1.31.4"
		baseOS := "ubuntu"
		imageTemplate := "capx-{{.BaseOS}}-{{.K8sVersion}}"
		expectedImageName := "capx-ubuntu-1.31.4"

		// Create NutanixMachine with ImageLookup
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ImageLookup: &infrav1.NutanixImageLookup{
					BaseOS: baseOS,
					Format: &imageTemplate,
				},
				SystemDiskSize: resource.MustParse("40Gi"),
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: k8sVersion,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock converged client
		mockConvergedClient := NewMockConvergedClient(ctrl)
		expectedImage := &imageModels.Image{
			ExtId: ptr.To("f47ac10b-58cc-4372-a567-0e02b2c3d479"),
			Name:  ptr.To(expectedImageName),
		}

		// Mock GetImageByLookup to return the expected image
		mockConvergedClient.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
			[]imageModels.Image{*expectedImage}, nil,
		)

		// Mock ImageMarkedForDeletion to return true (image is being deleted)
		runningStatus := prismModels.TASKSTATUS_RUNNING
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(
			[]prismModels.Task{
				{
					ExtId:     ptr.To("task-uuid-123"),
					Operation: ptr.To("kImageDelete"),
					Status:    &runningStatus,
					EntitiesAffected: []prismModels.EntityReference{
						{
							ExtId: expectedImage.ExtId,
						},
					},
				},
			}, nil,
		)

		// Create machine context
		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Test getSystemDisk
		systemDisk, err := getSystemDisk(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")})

		// Verify results
		assert.Error(t, err)
		assert.Nil(t, systemDisk)
		assert.Contains(t, err.Error(), "system disk image")
		assert.Contains(t, err.Error(), "is being deleted")
	})

	t.Run("should handle ImageLookup with template parsing error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		k8sVersion := "v1.31.4"
		baseOS := "ubuntu"
		invalidTemplate := "invalid-template-{{.InvalidField}}"

		// Create NutanixMachine with ImageLookup
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ImageLookup: &infrav1.NutanixImageLookup{
					BaseOS: baseOS,
					Format: &invalidTemplate,
				},
				SystemDiskSize: resource.MustParse("40Gi"),
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: k8sVersion,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock converged client
		mockConvergedClient := NewMockConvergedClient(ctrl)

		// Create machine context
		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Test getSystemDisk
		systemDisk, err := getSystemDisk(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")})

		// Verify results
		assert.Error(t, err)
		assert.Nil(t, systemDisk)
		assert.Contains(t, err.Error(), "failed to substitute string")
	})

	t.Run("should handle ImageLookup with no images found", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		k8sVersion := "v1.31.4"
		baseOS := "ubuntu"
		imageTemplate := "capx-{{.BaseOS}}-{{.K8sVersion}}"

		// Create NutanixMachine with ImageLookup
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ImageLookup: &infrav1.NutanixImageLookup{
					BaseOS: baseOS,
					Format: &imageTemplate,
				},
				SystemDiskSize: resource.MustParse("40Gi"),
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: k8sVersion,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock converged client
		mockConvergedClient := NewMockConvergedClient(ctrl)

		// Mock GetImageByLookup to return empty list
		mockConvergedClient.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
			[]imageModels.Image{}, nil,
		)

		// Create machine context
		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Test getSystemDisk
		systemDisk, err := getSystemDisk(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")})

		// Verify results
		assert.Error(t, err)
		assert.Nil(t, systemDisk)
		assert.Contains(t, err.Error(), "failed to find image with filter")
	})

	t.Run("should handle ImageLookup with multiple images and return latest", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		k8sVersion := "v1.31.4"
		baseOS := "ubuntu"
		imageTemplate := "capx-{{.BaseOS}}-{{.K8sVersion}}"
		expectedImageName := "capx-ubuntu-1.31.4"

		// Create NutanixMachine with ImageLookup
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ImageLookup: &infrav1.NutanixImageLookup{
					BaseOS: baseOS,
					Format: &imageTemplate,
				},
				SystemDiskSize: resource.MustParse("40Gi"),
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: k8sVersion,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock converged client
		mockConvergedClient := NewMockConvergedClient(ctrl)

		// Create multiple images with different creation times
		olderImage := imageModels.Image{
			ExtId:      ptr.To("older-image-uuid"),
			Name:       ptr.To(expectedImageName),
			CreateTime: ptr.To(time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC)),
		}
		newerImage := imageModels.Image{
			ExtId:      ptr.To("newer-image-uuid"),
			Name:       ptr.To(expectedImageName),
			CreateTime: ptr.To(time.Date(2023, 10, 2, 0, 0, 0, 0, time.UTC)),
		}

		// Mock GetImageByLookup to return multiple images
		mockConvergedClient.MockImages.EXPECT().List(gomock.Any(), gomock.Any()).Return(
			[]imageModels.Image{olderImage, newerImage}, nil,
		)

		// Mock ImageMarkedForDeletion to return false
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(
			[]prismModels.Task{}, nil,
		)

		// Create machine context
		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Test getSystemDisk
		systemDisk, err := getSystemDisk(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")})

		// Verify results - should return the newer image
		assert.NoError(t, err)
		assert.NotNil(t, systemDisk)

		vmDiskIntf := systemDisk.GetBackingInfo()
		assert.NotNil(t, vmDiskIntf)
		vmDisk, ok := vmDiskIntf.(vmmModels.VmDisk)
		assert.Equal(t, true, ok)
		assert.Equal(t, int64(2*21474836480), *vmDisk.DiskSizeBytes)

		imageIntf := vmDisk.DataSource.GetReference()
		assert.NotNil(t, imageIntf)
		imageRef, ok := imageIntf.(vmmModels.ImageReference)
		assert.Equal(t, true, ok)

		assert.Equal(t, "newer-image-uuid", *imageRef.ImageExtId)
	})

	t.Run("should handle ImageLookup with nil ImageLookup", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"

		// Create NutanixMachine without ImageLookup or Image
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				SystemDiskSize: resource.MustParse("40Gi"),
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock converged client
		mockConvergedClient := NewMockConvergedClient(ctrl)

		// Create machine context
		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Test getSystemDisk - this should panic due to nil nodeOSImage
		// The function has a bug where it doesn't handle the case where both Image and ImageLookup are nil
		assert.Panics(t, func() {
			_, _ = getSystemDisk(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")})
		})
	})
}

func expectDeleteTaskRunning(mock *MockConvergedClientWrapper, taskUUID string) {
	mock.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
		ExtId:  ptr.To(taskUUID),
		Status: ptr.To(prismModels.TASKSTATUS_RUNNING),
	}, nil)
}

func TestNutanixMachineReconciler_Reconcile_deleteWhenNutanixClusterGone(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	require.NoError(t, capiv1beta2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	now := metav1.Now()
	machineUID := apitypes.UID(uuid.New().String())
	machine := &capiv1beta2.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-vm",
			Namespace: "default",
			UID:       machineUID,
			Labels: map[string]string{
				capiv1beta2.ClusterNameLabel: "t2n1-15",
			},
		},
	}
	cluster := &capiv1beta2.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "t2n1-15",
			Namespace: "default",
		},
		Spec: capiv1beta2.ClusterSpec{
			InfrastructureRef: capiv1beta2.ContractVersionedObjectReference{
				APIGroup: infrav1.GroupVersion.Group,
				Kind:     infrav1.NutanixClusterKind,
				Name:     "t2n1-15-8m874",
			},
		},
	}
	ntnxMachine := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-machine",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{infrav1.NutanixMachineFinalizer, infrav1.DeprecatedNutanixMachineFinalizer},
			Labels: map[string]string{
				capiv1beta2.ClusterNameLabel: "t2n1-15",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: capiv1beta2.GroupVersion.String(),
				Kind:       "Machine",
				Name:       machine.Name,
				UID:        machineUID,
				Controller: ptr.To(true),
			}},
		},
		Spec: infrav1.NutanixMachineSpec{
			VCPUsPerSocket: int32(minVCPUsPerSocket),
			MemorySize:     minMachineMemorySize,
			SystemDiskSize: minMachineSystemDiskSize,
			VCPUSockets:    int32(minVCPUSockets),
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine, cluster, ntnxMachine).Build()
	reconciler := &NutanixMachineReconciler{Client: fakeClient, Scheme: scheme}

	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: ntnxMachine.Namespace, Name: ntnxMachine.Name},
	})
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)

	updated := &infrav1.NutanixMachine{}
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(ntnxMachine), updated)
	assert.True(t, apierrors.IsNotFound(err), "expected NutanixMachine to be fully deleted after finalizer removal, got: %v", err)
}

func TestNutanixMachineReconciler_ReconcileDelete(t *testing.T) {
	t.Run("should keep finalizers when NutanixCluster is gone and a VM is recorded", func(t *testing.T) {
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-machine",
				Namespace:  "default",
				Finalizers: []string{infrav1.NutanixMachineFinalizer},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}

		rctx := &nctx.MachineContext{
			Context:        context.Background(),
			Machine:        &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-vm"}},
			NutanixMachine: ntnxMachine,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: nutanixClusterGoneRequeueAfter}, result)
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
		cond := v1beta1conditions.Get(ntnxMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, infrav1.DeletionFailed, cond.Reason)
	})

	t.Run("should remove finalizers when NutanixCluster is gone and no VM is recorded", func(t *testing.T) {
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-machine",
				Namespace:  "default",
				Finalizers: []string{infrav1.NutanixMachineFinalizer, infrav1.DeprecatedNutanixMachineFinalizer},
			},
		}

		rctx := &nctx.MachineContext{
			Context:        context.Background(),
			Machine:        &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-vm"}},
			NutanixMachine: ntnxMachine,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)
		assert.Empty(t, ntnxMachine.Finalizers)
	})

	t.Run("should handle empty VM UUID by removing finalizers", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with empty VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				// VM UUID is empty
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
		}

		// Add finalizers to test removal
		ntnxMachine.Finalizers = []string{
			infrav1.NutanixMachineFinalizer,
			infrav1.DeprecatedNutanixMachineFinalizer,
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock client
		mockConvergedClient := NewMockConvergedClient(ctrl)

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)
		assert.NotContains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
		assert.NotContains(t, ntnxMachine.Finalizers, infrav1.DeprecatedNutanixMachineFinalizer)
	})

	t.Run("should handle VM not found by removing finalizers", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		// Add finalizers to test removal
		ntnxMachine.Finalizers = []string{
			infrav1.NutanixMachineFinalizer,
			infrav1.DeprecatedNutanixMachineFinalizer,
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		// Return a not found error to simulate VM not existing
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(nil,
			&converged.APIError{Kind: converged.ErrNotFound, Message: "vm not found"})

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)
		assert.NotContains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
		assert.NotContains(t, ntnxMachine.Finalizers, infrav1.DeprecatedNutanixMachineFinalizer)
	})

	t.Run("should handle VM name mismatch by returning error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		wrongVMName := "wrong-vm-name"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock VM with wrong name
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(wrongVMName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Project = vmmModels.NewProjectReference()
		vm.Project.ExtId = &projectUUID

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "did not match Machine name")
		assert.Contains(t, err.Error(), "or NutanixMachineName")
		assert.Equal(t, reconcile.Result{}, result)
	})

	t.Run("should handle VM deletion with converged client error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock VM
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Project = vmmModels.NewProjectReference()
		vm.Project.ExtId = &projectUUID

		// Create mock client
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(nil, errors.New("converged client error"))

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results - should return error
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "converged client error")
		assert.Equal(t, reconcile.Result{}, result)
	})

	t.Run("should handle VM deletion without volume groups", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock VM without volume groups
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.Disks = []vmmModels.Disk{}
		vm.ExtId = ptr.To(vmUUID)
		vm.Project = vmmModels.NewProjectReference()
		vm.Project.ExtId = &projectUUID

		// Create mock client
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)
		// Mock DeleteAsync to return a task
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return("task-uuid-123").AnyTimes()
		expectDeleteTaskRunning(mockConvergedClient, "task-uuid-123")

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results - should proceed to VM deletion (volume group detach is handled internally)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, "task-uuid-123", ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
	})

	t.Run("should successfully delete VM and requeue", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock VM without volume groups
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.Disks = []vmmModels.Disk{}
		vm.ExtId = ptr.To(vmUUID)
		vm.Project = vmmModels.NewProjectReference()
		vm.Project.ExtId = &projectUUID

		// Create mock client
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return("task-uuid-123").AnyTimes()
		expectDeleteTaskRunning(mockConvergedClient, "task-uuid-123")

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results - should proceed to VM deletion
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, "task-uuid-123", ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
	})

	t.Run("should handle various error scenarios", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock client
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(nil, errors.New("VM not found"))

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "error finding VM")
		assert.Equal(t, reconcile.Result{}, result)
	})

	t.Run("should return error when VMHasTaskInProgress fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock VM
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Project = vmmModels.NewProjectReference()
		vm.Project.ExtId = &projectUUID

		// Create mock clients
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), gomock.Any()).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, errors.New("failed to list tasks"))

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results - should fail with VmHasTaskInProgress error
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to list tasks")
		assert.Equal(t, reconcile.Result{}, result)
	})

	t.Run("should proceed with deletion when VmHasTaskInProgress returns false", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock VM without volume groups
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Project = vmmModels.NewProjectReference()
		vm.Project.ExtId = &projectUUID

		// Create mock clients

		mockConvergedClient := NewMockConvergedClient(ctrl)
		// Mock FindVMByUUID to return VM
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), gomock.Any()).Return(vm, nil)

		// Mock VmHasTaskInProgress to return false
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil)

		// Mock DeleteAsync to proceed with deletion since no task is in progress
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return("delete-task-uuid-123").AnyTimes()
		expectDeleteTaskRunning(mockConvergedClient, "delete-task-uuid-123")

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results - should proceed with deletion when no task UUID is found
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, "delete-task-uuid-123", ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
	})

	t.Run("should requeue when VmHasTaskInProgress returns true", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "ZXJnb24=:b4b17e07-b81c-43f4-9bf5-62149975d58f"
		projectUUID := "test-project-uuid"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock VM
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Project = vmmModels.NewProjectReference()
		vm.Project.ExtId = &projectUUID

		// Create mock clients
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), gomock.Any()).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(
			[]prismModels.Task{{
				ExtId:  ptr.To(taskUUID),
				Status: ptr.To(prismModels.TASKSTATUS_RUNNING),
			}, {
				ExtId:  ptr.To(taskUUID),
				Status: ptr.To(prismModels.TASKSTATUS_QUEUED),
			}}, nil)

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results - should requeue when task is in progress
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
	})

	t.Run("should wait when recorded VM is decoupled and recovered VM is missing", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "cp1"
		vmUUID := "e530a7a6-3e93-4408-77af-d7ce41a3997c"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "cp1",
				Namespace:  "default",
				Finalizers: []string{infrav1.NutanixMachineFinalizer},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: vmName},
			Spec:       capiv1beta2.MachineSpec{FailureDomain: metroSiteFailureDomainPrefix + "metro0-s1"},
		}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().GroupsGetEntities(gomock.Any(), gomock.Any()).Return(drConfigGroupsResponse(drRoleDecoupled), nil).AnyTimes()
		mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), gomock.Any()).Return([]vmmModels.Vm{}, nil).AnyTimes()

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			NutanixClient:   &prismclientv3.Client{V3: mockV3},
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
		assert.Equal(t, vmUUID, ntnxMachine.Annotations[skippedDecoupledVMUUIDAnnotation])
	})

	t.Run("should delete recovered VM instead of decoupled original", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "cp1"
		originalUUID := "e530a7a6-3e93-4408-77af-d7ce41a3997c"
		recoveredUUID := "11111111-2222-3333-4444-555555555555"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "cp1",
				Namespace:  "default",
				Finalizers: []string{infrav1.NutanixMachineFinalizer},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: originalUUID},
		}
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: vmName},
			Spec:       capiv1beta2.MachineSpec{FailureDomain: metroSiteFailureDomainPrefix + "metro0-s1"},
		}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		originalVM := vmmModels.NewVm()
		originalVM.Name = ptr.To(vmName)
		originalVM.ExtId = ptr.To(originalUUID)
		recoveredVM := vmmModels.NewVm()
		recoveredVM.Name = ptr.To(vmName)
		recoveredVM.ExtId = ptr.To(recoveredUUID)
		recoveredVM.Disks = []vmmModels.Disk{}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().GroupsGetEntities(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, req *prismclientv3.GroupsGetEntitiesRequest) (*prismclientv3.GroupsGetEntitiesResponse, error) {
				if strings.Contains(req.FilterCriteria, originalUUID) {
					return drConfigGroupsResponse(drRoleDecoupled), nil
				}
				return drConfigGroupsResponse("kActive"), nil
			},
		).AnyTimes()
		mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), gomock.Any()).Return([]vmmModels.Vm{*originalVM, *recoveredVM}, nil).AnyTimes()
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), recoveredUUID).Return(recoveredVM, nil).AnyTimes()
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: recoveredUUID}).Return(nil, nil)
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), recoveredUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return("task-uuid-recovered").AnyTimes()
		expectDeleteTaskRunning(mockConvergedClient, "task-uuid-recovered")

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			NutanixClient:   &prismclientv3.Client{V3: mockV3},
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, recoveredUUID, ntnxMachine.Annotations[recoveredVMUUIDAnnotation])
		assert.Equal(t, "task-uuid-recovered", ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should remove finalizers after recovered VM is gone", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "cp1"
		originalUUID := "e530a7a6-3e93-4408-77af-d7ce41a3997c"
		recoveredUUID := "11111111-2222-3333-4444-555555555555"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cp1",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
					infrav1.DeprecatedNutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					skippedDecoupledVMUUIDAnnotation: originalUUID,
					recoveredVMUUIDAnnotation:        recoveredUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: originalUUID},
		}
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: vmName},
			Spec:       capiv1beta2.MachineSpec{FailureDomain: metroSiteFailureDomainPrefix + "metro0-s1"},
		}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().GroupsGetEntities(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, req *prismclientv3.GroupsGetEntitiesRequest) (*prismclientv3.GroupsGetEntitiesResponse, error) {
				if strings.Contains(req.FilterCriteria, originalUUID) {
					return drConfigGroupsResponse(drRoleDecoupled), nil
				}
				return drConfigGroupsResponse("kActive"), nil
			},
		).AnyTimes()
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), recoveredUUID).Return(nil, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			NutanixClient:   &prismclientv3.Client{V3: mockV3},
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)
		assert.NotContains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
		assert.NotContains(t, ntnxMachine.Finalizers, infrav1.DeprecatedNutanixMachineFinalizer)
	})

	t.Run("should delete migrated VM by name after DR removed the decoupled original", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "cp1"
		originalUUID := "e530a7a6-3e93-4408-77af-d7ce41a3997c"
		migratedUUID := "11111111-2222-3333-4444-555555555555"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "cp1",
				Namespace:  "default",
				Finalizers: []string{infrav1.NutanixMachineFinalizer},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: originalUUID},
		}
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: vmName},
			Spec:       capiv1beta2.MachineSpec{FailureDomain: metroSiteFailureDomainPrefix + "metro0-s1"},
		}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		migratedVM := vmmModels.NewVm()
		migratedVM.Name = ptr.To(vmName)
		migratedVM.ExtId = ptr.To(migratedUUID)
		migratedVM.Disks = []vmmModels.Disk{}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		// DR already deleted the decoupled leftover, so groups no longer reports kDecoupled.
		mockV3.EXPECT().GroupsGetEntities(gomock.Any(), gomock.Any()).Return(drConfigGroupsResponse("kActive"), nil).AnyTimes()
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), originalUUID).Return(nil, nil)
		mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), gomock.Any()).Return([]vmmModels.Vm{*migratedVM}, nil).AnyTimes()
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), migratedUUID).Return(migratedVM, nil).AnyTimes()
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: migratedUUID}).Return(nil, nil)
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), migratedUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return("task-uuid-migrated").AnyTimes()
		expectDeleteTaskRunning(mockConvergedClient, "task-uuid-migrated")

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			NutanixClient:   &prismclientv3.Client{V3: mockV3},
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, migratedUUID, ntnxMachine.Annotations[recoveredVMUUIDAnnotation])
		assert.Equal(t, "task-uuid-migrated", ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should not call groups API on non-metro delete even if v3 client is present", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "worker-1"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "worker-1",
				Namespace:  "default",
				Finalizers: []string{infrav1.NutanixMachineFinalizer},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Disks = []vmmModels.Disk{}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().GroupsGetEntities(gomock.Any(), gomock.Any()).Times(0)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return("task-uuid-non-metro").AnyTimes()
		expectDeleteTaskRunning(mockConvergedClient, "task-uuid-non-metro")

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			NutanixClient:   &prismclientv3.Client{V3: mockV3},
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
		assert.Equal(t, "task-uuid-non-metro", ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Empty(t, ntnxMachine.Annotations[skippedDecoupledVMUUIDAnnotation])
	})

	t.Run("should requeue a running deletion task without calling DeleteAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "delete-task-uuid-123"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					VMDeletionTaskIDAnnotation: taskUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		expectDeleteTaskRunning(mockConvergedClient, taskUUID)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should remove finalizers when the deletion task succeeded and the VM is gone", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "delete-task-uuid-123"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
					infrav1.DeprecatedNutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					VMDeletionTaskIDAnnotation: taskUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(nil, converged.ErrNotFound)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{}, result)
		assert.Empty(t, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.NotContains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
		assert.NotContains(t, ntnxMachine.Finalizers, infrav1.DeprecatedNutanixMachineFinalizer)
	})

	t.Run("should mark deletion failed when the deletion task failed", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "delete-task-uuid-123"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					VMDeletionTaskIDAnnotation: taskUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_FAILED),
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to delete VM")
		assert.Equal(t, reconcile.Result{}, result)
		assert.Empty(t, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Equal(t, infrav1.DeletionFailed, v1beta1conditions.GetReason(ntnxMachine, infrav1.VMProvisionedCondition))
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("keeps the parent task error message when the deletion task failed without failed subtasks", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		taskUUID := "delete-task-uuid-123"
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-machine",
				Namespace:   "default",
				Finalizers:  []string{infrav1.NutanixMachineFinalizer},
				Annotations: map[string]string{VMDeletionTaskIDAnnotation: taskUUID},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: "f47ac10b-58cc-4372-a567-0e02b2c3d479"},
		}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:         ptr.To(taskUUID),
			Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
			ErrorMessages: []prismErrors.AppMessage{{Code: ptr.To("VMM-30401"), Message: ptr.To("VM is protected by a recovery plan")}},
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-vm"}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}

		_, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		require.Error(t, err)
		assert.ErrorContains(t, err, "VM is protected by a recovery plan")
		cond := v1beta1conditions.Get(ntnxMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, infrav1.DeletionFailed, cond.Reason)
		assert.Contains(t, cond.Message, "VM is protected by a recovery plan")
	})

	t.Run("should fall through to delete when the recorded deletion task is missing", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		oldTaskUUID := "missing-delete-task"
		newTaskUUID := "new-delete-task"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					VMDeletionTaskIDAnnotation: oldTaskUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Disks = []vmmModels.Disk{}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), oldTaskUUID).Return(nil, converged.ErrNotFound)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return(newTaskUUID).AnyTimes()
		expectDeleteTaskRunning(mockConvergedClient, newTaskUUID)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, newTaskUUID, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should mark deletion failed when the deletion task was canceled", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "delete-task-uuid-123"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					VMDeletionTaskIDAnnotation: taskUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_CANCELED),
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "was canceled")
		assert.Equal(t, reconcile.Result{}, result)
		assert.Empty(t, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Equal(t, infrav1.DeletionFailed, v1beta1conditions.GetReason(ntnxMachine, infrav1.VMProvisionedCondition))
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should requeue a canceling deletion task without calling DeleteAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "delete-task-uuid-123"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					VMDeletionTaskIDAnnotation: taskUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_CANCELING),
		}, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should requeue when the deletion task has no status yet", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "delete-task-uuid-123"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					VMDeletionTaskIDAnnotation: taskUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: nil,
		}, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should requeue and keep the annotation on a transient Tasks.Get error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "delete-task-uuid-123"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					VMDeletionTaskIDAnnotation: taskUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(nil, errors.New("transient read error"))

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should issue a new delete when the deletion task succeeded but the VM is still present", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		oldTaskUUID := "old-delete-task"
		newTaskUUID := "new-delete-task"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
				Annotations: map[string]string{
					VMDeletionTaskIDAnnotation: oldTaskUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Disks = []vmmModels.Disk{}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), oldTaskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(oldTaskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return(newTaskUUID).AnyTimes()
		expectDeleteTaskRunning(mockConvergedClient, newTaskUUID)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, newTaskUUID, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should requeue without resubmitting when a delete task finishes in the same reconcile but the VM remains", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "delete-task-uuid-123"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Disks = []vmmModels.Disk{}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		// Initial lookup before submit.
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return(taskUUID).AnyTimes()
		// Same-reconcile poll after submit: task already succeeded.
		mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)
		// allowSubmit=false lookup: VM still present, so requeue without a second DeleteAsync.
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Empty(t, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})

	t.Run("should requeue without resubmitting when DeleteAsync returns an empty task UUID", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Finalizers: []string{
					infrav1.NutanixMachineFinalizer,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}}
		ntnxCluster := &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}

		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.Disks = []vmmModels.Disk{}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)
		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(gomock.Any(), vmUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return("").AnyTimes()
		// Empty task UUID skips Tasks.Get; allowSubmit=false sees the VM again and requeues.
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmUUID}).Return(nil, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		result, err := (&NutanixMachineReconciler{}).reconcileDelete(rctx)
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Empty(t, ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
		assert.Contains(t, ntnxMachine.Finalizers, infrav1.NutanixMachineFinalizer)
	})
}

func TestNutanixMachineReconciler_getOrMintVMCreationRequestID(t *testing.T) {
	t.Run("mints and durably persists a new request ID via a patch that captures the annotation diff", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
		}

		mockK8sClient := mockctlclient.NewMockClient(ctrl)

		var appliedPatch []byte
		mockK8sClient.EXPECT().Patch(ctx, gomock.AssignableToTypeOf(&infrav1.NutanixMachine{}), gomock.Any()).DoAndReturn(
			func(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
				data, err := patch.Data(obj)
				require.NoError(t, err)
				appliedPatch = data
				return nil
			},
		)

		reconciler := &NutanixMachineReconciler{Client: mockK8sClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: ntnxMachine}

		requestID, err := reconciler.getOrMintVMCreationRequestID(rctx)
		require.NoError(t, err)

		_, err = uuid.Parse(requestID)
		require.NoError(t, err, "minted request ID should be a valid UUID")

		// The patch sent to the API server must actually contain the new annotation - if the
		// diff were computed against a baseline captured after the mutation, this would be
		// empty and the annotation would never become durable.
		assert.Contains(t, string(appliedPatch), VMCreationRequestIDAnnotation)
		assert.Contains(t, string(appliedPatch), requestID)
		assert.Equal(t, requestID, ntnxMachine.Annotations[VMCreationRequestIDAnnotation])
	})

	t.Run("reuses a previously persisted request ID instead of minting or patching again", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		existingRequestID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: existingRequestID,
				},
			},
		}

		// No Patch expectation is set: a second reconcile that finds the annotation already
		// persisted (e.g. after the first Create failed/timed out) must reuse it as-is rather
		// than minting a new one, so the retried Create stays idempotent against the same task.
		mockK8sClient := mockctlclient.NewMockClient(ctrl)

		reconciler := &NutanixMachineReconciler{Client: mockK8sClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: ntnxMachine}

		requestID, err := reconciler.getOrMintVMCreationRequestID(rctx)
		require.NoError(t, err)
		assert.Equal(t, existingRequestID, requestID)
	})

	t.Run("keeps unpersisted in-memory changes across the request-id patch", func(t *testing.T) {
		ctx := context.Background()
		// The API object has neither the finalizer nor bootstrapRef yet. reconcileNormal
		// and ensureBootstrapRef set them in memory before this patch runs.
		stored := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
		}
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		live.Finalizers = []string{infrav1.NutanixMachineFinalizer}
		live.Spec.BootstrapRef = &corev1.ObjectReference{
			APIVersion: "v1",
			Kind:       infrav1.NutanixMachineBootstrapRefKindSecret,
			Name:       "bootstrap-secret",
			Namespace:  "default",
		}

		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: live}

		requestID, err := reconciler.getOrMintVMCreationRequestID(rctx)
		require.NoError(t, err)
		require.NotNil(t, live.Spec.BootstrapRef, "in-memory bootstrapRef must survive the patch response")
		assert.Equal(t, "bootstrap-secret", live.Spec.BootstrapRef.Name)
		assert.Equal(t, []string{infrav1.NutanixMachineFinalizer}, live.Finalizers, "in-memory finalizer must survive the patch response")
		assert.Equal(t, requestID, live.Annotations[VMCreationRequestIDAnnotation])

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-machine"}, persisted))
		assert.Equal(t, requestID, persisted.Annotations[VMCreationRequestIDAnnotation])
	})
}

func TestNutanixMachineReconciler_persistFailedVMCreateBackoff(t *testing.T) {
	t.Run("sets retry-after and clears request-id in one patch", func(t *testing.T) {
		ctx := context.Background()
		existingRequestID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		stored := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: existingRequestID,
				},
			},
		}
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: live}
		retryAt := time.Date(2026, 11, 19, 12, 30, 0, 0, time.UTC)

		require.NoError(t, reconciler.persistFailedVMCreateBackoff(rctx, &retryAt, 1))
		assert.Empty(t, live.Annotations[VMCreationRequestIDAnnotation])
		assert.Equal(t, retryAt.Format(time.RFC3339), live.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, "1", live.Annotations[VMCreateFailureCountAnnotation])

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-machine"}, persisted))
		assert.Empty(t, persisted.Annotations[VMCreationRequestIDAnnotation])
		assert.Equal(t, retryAt.Format(time.RFC3339), persisted.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, "1", persisted.Annotations[VMCreateFailureCountAnnotation])
	})

	t.Run("exhausted retries clear retry-after and keep the count", func(t *testing.T) {
		ctx := context.Background()
		stored := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation:  "f47ac10b-58cc-4372-a567-0e02b2c3d479",
					VMCreateRetryAfterAnnotation:   time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					VMCreateFailureCountAnnotation: "3",
				},
			},
		}
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: live}

		require.NoError(t, reconciler.persistFailedVMCreateBackoff(rctx, nil, maxFailedVMCreateAttempts))
		assert.Empty(t, live.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, live.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, "4", live.Annotations[VMCreateFailureCountAnnotation])
	})
}

func TestNutanixMachineReconciler_clearVMCreateRetryAfter(t *testing.T) {
	t.Run("removes retry-after annotation", func(t *testing.T) {
		ctx := context.Background()
		stored := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreateRetryAfterAnnotation:   time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					VMCreateFailureCountAnnotation: "2",
				},
			},
		}
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: live}

		require.NoError(t, reconciler.clearVMCreateRetryAfter(rctx))
		assert.Empty(t, live.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, "2", live.Annotations[VMCreateFailureCountAnnotation])

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-machine"}, persisted))
		assert.Empty(t, persisted.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, "2", persisted.Annotations[VMCreateFailureCountAnnotation])
	})

	t.Run("is a no-op when annotation absent", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockK8sClient := mockctlclient.NewMockClient(ctrl)
		reconciler := &NutanixMachineReconciler{Client: mockK8sClient}
		rctx := &nctx.MachineContext{
			Context:        context.Background(),
			NutanixMachine: &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"}},
		}
		require.NoError(t, reconciler.clearVMCreateRetryAfter(rctx))
	})
}

func TestNutanixMachineReconciler_clearVMCreateRecoveryAnnotations(t *testing.T) {
	t.Run("removes retry-after and failure count", func(t *testing.T) {
		ctx := context.Background()
		stored := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreateRetryAfterAnnotation:   time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					VMCreateFailureCountAnnotation: "2",
					VMCreationRequestIDAnnotation:  "c58c7742-7e3e-41d3-a333-d958095a799c",
				},
			},
		}
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: live}

		require.NoError(t, reconciler.clearVMCreateRecoveryAnnotations(rctx))
		assert.Empty(t, live.Annotations[VMCreateRetryAfterAnnotation])
		assert.Empty(t, live.Annotations[VMCreateFailureCountAnnotation])
		assert.Equal(t, "c58c7742-7e3e-41d3-a333-d958095a799c", live.Annotations[VMCreationRequestIDAnnotation])

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-machine"}, persisted))
		assert.Empty(t, persisted.Annotations[VMCreateFailureCountAnnotation])
		assert.Equal(t, "c58c7742-7e3e-41d3-a333-d958095a799c", persisted.Annotations[VMCreationRequestIDAnnotation])
	})
}

func Test_errIfVMCreateBackoffActive(t *testing.T) {
	fixedNow := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	oldNow := nowFunc
	nowFunc = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowFunc = oldNow })

	t.Run("returns delayed error while backoff active", func(t *testing.T) {
		rctx := &nctx.MachineContext{
			Context: context.Background(),
			NutanixMachine: &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				VMCreateRetryAfterAnnotation: fixedNow.Add(5 * time.Minute).Format(time.RFC3339),
			}}},
		}
		err := errIfVMCreateBackoffActive(rctx)
		require.Error(t, err)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, 5*time.Minute, after)
	})

	t.Run("nil when backoff expired", func(t *testing.T) {
		rctx := &nctx.MachineContext{
			Context: context.Background(),
			NutanixMachine: &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				VMCreateRetryAfterAnnotation: fixedNow.Add(-time.Minute).Format(time.RFC3339),
			}}},
		}
		require.NoError(t, errIfVMCreateBackoffActive(rctx))
	})

	t.Run("nil when annotation absent", func(t *testing.T) {
		rctx := &nctx.MachineContext{
			Context:        context.Background(),
			NutanixMachine: &infrav1.NutanixMachine{},
		}
		require.NoError(t, errIfVMCreateBackoffActive(rctx))
	})
}

func TestNutanixMachineReconciler_recoverStickyFailedVMCreate(t *testing.T) {
	fixedNow := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	oldNow := nowFunc
	nowFunc = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowFunc = oldNow })

	t.Run("arms durable backoff, clears request id, sets condition, no failureReason", func(t *testing.T) {
		ctx := context.Background()
		existingRequestID := "c58c7742-7e3e-41d3-a333-d958095a799c"
		stored := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: existingRequestID,
				},
			},
		}
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-machine"}},
			NutanixMachine:  live,
			ConvergedClient: nil,
		}

		createErr := fmt.Errorf("failed to create VM test-machine: task ZXJnb24=:d0b4dc17 failed: not enough cores")
		err := reconciler.recoverStickyFailedVMCreate(rctx, createErr)
		require.Error(t, err)

		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, failedVMCreateRetryAfter, after)
		assert.Empty(t, live.Annotations[VMCreationRequestIDAnnotation])
		assert.Equal(t, fixedNow.Add(failedVMCreateRetryAfter).UTC().Format(time.RFC3339), live.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, "1", live.Annotations[VMCreateFailureCountAnnotation])
		assert.Nil(t, live.Status.FailureReason, "must not set failureReason or reconcile stops")
		assert.Nil(t, live.Status.FailureMessage)

		cond := v1beta1conditions.Get(live, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionFalse, cond.Status)
		assert.Equal(t, infrav1.VMProvisionedTaskFailed, cond.Reason)
		assert.Equal(t, capiv1beta1.ConditionSeverityError, cond.Severity)
		assert.Contains(t, cond.Message, "not enough cores")
		assert.Contains(t, cond.Message, failedVMCreateRetryAfter.String())
		assert.Contains(t, cond.Message, "attempt 1/4")

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-machine"}, persisted))
		assert.Empty(t, persisted.Annotations[VMCreationRequestIDAnnotation])
		assert.Equal(t, fixedNow.Add(failedVMCreateRetryAfter).UTC().Format(time.RFC3339), persisted.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, "1", persisted.Annotations[VMCreateFailureCountAnnotation])

		// Immediate re-entry (watch on annotation/status patch) must not create again.
		require.Error(t, errIfVMCreateBackoffActive(rctx))
	})

	t.Run("sets failureReason after the attempt budget is exhausted", func(t *testing.T) {
		ctx := context.Background()
		existingRequestID := "c58c7742-7e3e-41d3-a333-d958095a799c"
		stored := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation:  existingRequestID,
					VMCreateRetryAfterAnnotation:   fixedNow.Add(-time.Minute).Format(time.RFC3339),
					VMCreateFailureCountAnnotation: strconv.Itoa(maxFailedVMCreateAttempts - 1),
				},
			},
		}
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{
			Context:        ctx,
			Machine:        &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-machine"}},
			NutanixMachine: live,
		}

		createErr := fmt.Errorf("failed to create VM test-machine: task ZXJnb24=:d0b4dc17 failed: not enough cores")
		err := reconciler.recoverStickyFailedVMCreate(rctx, createErr)
		require.Error(t, err)
		_, ok := requeueAfterFromError(err)
		assert.False(t, ok, "exhausted retries must not schedule another backoff")

		assert.Empty(t, live.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, live.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, strconv.Itoa(maxFailedVMCreateAttempts), live.Annotations[VMCreateFailureCountAnnotation])
		require.NotNil(t, live.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *live.Status.FailureReason)
		require.NotNil(t, live.Status.FailureMessage)
		assert.Contains(t, *live.Status.FailureMessage, "not enough cores")
		assert.Contains(t, *live.Status.FailureMessage, "not retrying")

		cond := v1beta1conditions.Get(live, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, infrav1.VMProvisionedTaskFailed, cond.Reason)
		assert.Contains(t, cond.Message, "not retrying")

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-machine"}, persisted))
		assert.Empty(t, persisted.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, persisted.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, strconv.Itoa(maxFailedVMCreateAttempts), persisted.Annotations[VMCreateFailureCountAnnotation])
	})

	t.Run("does not arm backoff for non-task failures", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		existingRequestID := "c58c7742-7e3e-41d3-a333-d958095a799c"
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-machine",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: existingRequestID,
				},
			},
		}
		mockK8sClient := mockctlclient.NewMockClient(ctrl)
		reconciler := &NutanixMachineReconciler{Client: mockK8sClient}
		rctx := &nctx.MachineContext{
			Context:        context.Background(),
			Machine:        &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-machine"}},
			NutanixMachine: ntnxMachine,
		}

		createErr := errors.New("timeout awaiting headers")
		err := reconciler.recoverStickyFailedVMCreate(rctx, createErr)
		require.ErrorIs(t, err, createErr)
		assert.Equal(t, existingRequestID, ntnxMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, ntnxMachine.Annotations[VMCreateRetryAfterAnnotation])
	})

	t.Run("does not clear request id when VM UUID is already set", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		existingRequestID := "c58c7742-7e3e-41d3-a333-d958095a799c"
		vmUUID := "47be4497-e218-4800-6efc-400ee64592c2"
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-machine",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: existingRequestID,
				},
			},
			Status: infrav1.NutanixMachineStatus{VmUUID: vmUUID},
		}
		mockK8sClient := mockctlclient.NewMockClient(ctrl)
		reconciler := &NutanixMachineReconciler{Client: mockK8sClient}
		rctx := &nctx.MachineContext{
			Context:        context.Background(),
			Machine:        &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-machine"}},
			NutanixMachine: ntnxMachine,
		}

		createErr := fmt.Errorf("task abc failed: not enough cores")
		err := reconciler.recoverStickyFailedVMCreate(rctx, createErr)
		require.Error(t, err)
		_, ok := requeueAfterFromError(err)
		assert.False(t, ok)
		assert.Equal(t, existingRequestID, ntnxMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, ntnxMachine.Annotations[VMCreateRetryAfterAnnotation])
	})

	t.Run("clears the task id when only providerID records the VM so the task is not re-polled", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		existingRequestID := "c58c7742-7e3e-41d3-a333-d958095a799c"
		vmUUID := "47be4497-e218-4800-6efc-400ee64592c2"
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-machine",
				Annotations: map[string]string{
					VMCreationRequestIDAnnotation: existingRequestID,
					VMCreationTaskIDAnnotation:    "failed-task-uuid",
				},
			},
			Spec: infrav1.NutanixMachineSpec{ProviderID: GenerateProviderID(vmUUID)},
		}
		reconciler := &NutanixMachineReconciler{Client: mockctlclient.NewMockClient(ctrl)}
		rctx := &nctx.MachineContext{
			Context:        context.Background(),
			Machine:        &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-machine"}},
			NutanixMachine: ntnxMachine,
		}

		err := reconciler.recoverStickyFailedVMCreate(rctx, fmt.Errorf("task abc failed: not enough cores"))
		require.Error(t, err)
		assert.Empty(t, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
		assert.Equal(t, existingRequestID, ntnxMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, ntnxMachine.Annotations[VMCreateRetryAfterAnnotation])
		assert.Nil(t, ntnxMachine.Status.FailureReason)
	})
}

func TestNutanixMachineReconciler_adoptVMAfterFailedCreate(t *testing.T) {
	vmName := "test-machine"
	vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	existingRequestID := "c58c7742-7e3e-41d3-a333-d958095a799c"
	createErr := fmt.Errorf("failed to create VM %s: task abc failed: not enough cores", vmName)

	newCtx := func(client *v4Converged.Client) *nctx.MachineContext {
		return &nctx.MachineContext{
			Context: context.Background(),
			Machine: &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      vmName,
					Namespace: "default",
					Annotations: map[string]string{
						VMCreationRequestIDAnnotation: existingRequestID,
					},
				},
			},
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}},
			ConvergedClient: client,
			PCVersion:       "pc.7.5.0.5",
		}
	}

	t.Run("adopts a VM the failed task left behind and keeps the request id", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		found := vmmModels.NewVm()
		found.Name = ptr.To(vmName)
		found.ExtId = ptr.To(vmUUID)
		mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), gomock.Any()).Return([]vmmModels.Vm{*found}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(found, nil)

		rctx := newCtx(mockConvergedClient.Client)
		fakeClient := newGetOrCreateVMFakeClient(t, rctx.NutanixMachine)
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		vm, err := reconciler.adoptVMAfterFailedCreate(rctx, createErr, nil)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, vmUUID, ptr.Deref(vm.ExtId, ""))
		assert.Equal(t, existingRequestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, vmUUID, rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), rctx.NutanixMachine.Spec.ProviderID)

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(rctx.Context, client.ObjectKeyFromObject(rctx.NutanixMachine), persisted))
		assert.Equal(t, vmUUID, persisted.Status.VmUUID)
		assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), persisted.Spec.ProviderID)

		cond := v1beta1conditions.Get(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionTrue, cond.Status)
	})

	t.Run("returns nil when the recheck finds no VM so recovery can clear the request id", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), gomock.Any()).Return([]vmmModels.Vm{}, nil)

		rctx := newCtx(mockConvergedClient.Client)
		reconciler := &NutanixMachineReconciler{}
		vm, err := reconciler.adoptVMAfterFailedCreate(rctx, createErr, nil)
		require.NoError(t, err)
		assert.Nil(t, vm)
		assert.Equal(t, existingRequestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
	})

	t.Run("keeps the request id when the recheck itself fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, errors.New("list timed out"))

		rctx := newCtx(mockConvergedClient.Client)
		reconciler := &NutanixMachineReconciler{}
		vm, err := reconciler.adoptVMAfterFailedCreate(rctx, createErr, nil)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Equal(t, existingRequestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation])
	})

	t.Run("does not look up a VM for a non-task error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		rctx := newCtx(mockConvergedClient.Client)
		reconciler := &NutanixMachineReconciler{}
		vm, err := reconciler.adoptVMAfterFailedCreate(rctx, errors.New("timeout awaiting headers"), nil)
		require.NoError(t, err)
		assert.Nil(t, vm)
		assert.Equal(t, existingRequestID, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
	})

	t.Run("adopts on ClassAccepted sync 409 without task-failed text", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		found := vmmModels.NewVm()
		found.Name = ptr.To(vmName)
		found.ExtId = ptr.To(vmUUID)
		mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), gomock.Any()).Return([]vmmModels.Vm{*found}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(found, nil)

		acceptedErr := &converged.APIError{
			StatusCode:   409,
			PrismMessage: []converged.PrismMessage{{Code: "VMM-30101", Message: "VM already exists"}},
		}
		rctx := newCtx(mockConvergedClient.Client)
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, rctx.NutanixMachine)}
		vm, err := reconciler.adoptVMAfterFailedCreate(rctx, acceptedErr, nil)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, vmUUID, ptr.Deref(vm.ExtId, ""))
		assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), rctx.NutanixMachine.Spec.ProviderID)
		cond := v1beta1conditions.Get(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionTrue, cond.Status)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
	})

	t.Run("returns nil without failureReason for ClassAccepted when FindVM finds nothing", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), gomock.Any()).Return([]vmmModels.Vm{}, nil)

		acceptedErr := &converged.APIError{
			StatusCode:   409,
			PrismMessage: []converged.PrismMessage{{Code: "VMM-30101", Message: "VM already exists"}},
		}
		rctx := newCtx(mockConvergedClient.Client)
		reconciler := &NutanixMachineReconciler{}
		vm, err := reconciler.adoptVMAfterFailedCreate(rctx, acceptedErr, nil)
		require.NoError(t, err)
		assert.Nil(t, vm)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
	})

	t.Run("skips adopt for terminal child codes", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		terminalErr := &services.EnrichedTaskError{
			Err: &converged.TaskFailedError{
				TaskUUID: "abc",
				Messages: []converged.PrismMessage{{Code: "VMM-10011"}},
			},
			Parent:   []converged.PrismMessage{{Code: "VMM-10011"}},
			Children: []converged.PrismMessage{{Code: "VMM-30102"}},
		}
		rctx := newCtx(mockConvergedClient.Client)
		reconciler := &NutanixMachineReconciler{}
		vm, err := reconciler.adoptVMAfterFailedCreate(rctx, terminalErr, nil)
		require.NoError(t, err)
		assert.Nil(t, vm)
	})
}

func TestNutanixMachineReconciler_getOrCreateVM_classifiedCreateFailures(t *testing.T) {
	const (
		vmName       = "test-vm"
		vmUUID       = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		peUUID       = "00056024-f4f2-a6f6-0000-00000000e7f4"
		subnetUUID   = "b8c6d9f0-4c5e-4c5e-8c5e-4c5e4c5e4c5e"
		imageUUID    = "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4c5e4"
		clusterName  = "test-cluster"
		projectUUID  = "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4cabc"
		projectName  = "test-project"
		createTaskID = "create-task-uuid"
	)
	ctx := context.Background()

	acceptedErr := func() error {
		return &converged.APIError{
			StatusCode:   409,
			PrismMessage: []converged.PrismMessage{{Code: "VMM-30101", Message: "VM already exists"}},
		}
	}

	// setup mocks everything getOrCreateVM needs up to CreateAsync. The first
	// VMs.List is the pre-create lookup and returns no VM.
	setup := func(t *testing.T, ctrl *gomock.Controller) (*MockConvergedClientWrapper, *nctx.MachineContext, *NutanixMachineReconciler, client.Client) {
		t.Helper()
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec: infrav1.NutanixMachineSpec{
				VCPUSockets:    2,
				VCPUsPerSocket: 1,
				MemorySize:     resource.MustParse("4Gi"),
				SystemDiskSize: resource.MustParse("40Gi"),
				BootType:       infrav1.NutanixBootTypeLegacy,
				Project:        &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To(projectName)},
				Image:          &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(imageUUID)},
				Cluster:        infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(peUUID)},
				Subnets:        []infrav1.NutanixResourceIdentifier{{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(subnetUUID)}},
				BootstrapRef: &corev1.ObjectReference{
					Kind:      infrav1.NutanixMachineBootstrapRefKindSecret,
					Name:      "bootstrap-secret",
					Namespace: "default",
				},
			},
		}
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: vmName},
			Spec:       capiv1beta2.MachineSpec{Version: "v1.28.0"},
		}
		cluster := &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: "default"}}
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: "default"},
			Status: infrav1.NutanixClusterStatus{
				Conditions: capiv1beta1.Conditions{
					{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue},
				},
			},
		}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockV3Client := mocknutanixv3.NewMockService(ctrl)

		mockConvergedClient.MockResourceGroups.EXPECT().ListPrismElements(ctx, "rg-uuid").Return(
			[]converged.PrismElementInfo{{ExtId: peUUID, Name: "pe_cluster"}}, nil)
		mockConvergedClient.MockSubnets.EXPECT().Get(ctx, subnetUUID).Return(&subnetModels.Subnet{ExtId: ptr.To(subnetUUID)}, nil)
		createdCategory := &prismModels.Category{
			ExtId: ptr.To("category-ext-id"),
			Key:   ptr.To(infrav1.DefaultCAPICategoryKeyForName),
			Value: ptr.To(clusterName),
		}
		gomock.InOrder(
			mockConvergedClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Category{}, nil),
			mockConvergedClient.MockCategories.EXPECT().Create(ctx, gomock.Any()).Return(createdCategory, nil),
			mockConvergedClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Category{*createdCategory}, nil).AnyTimes(),
		)
		mockConvergedClient.MockImages.EXPECT().Get(ctx, imageUUID).Return(&imageModels.Image{ExtId: ptr.To(imageUUID)}, nil)
		// ImageMarkedForDeletion check.
		mockConvergedClient.MockTasks.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Task{}, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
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

	run := func(r *NutanixMachineReconciler, rctx *nctx.MachineContext) (*vmmModels.Vm, error) {
		return r.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: ptr.To(projectUUID), Name: ptr.To(projectName)}, &projectModels.ResourceGroup{ExtId: ptr.To("rg-uuid")})
	}

	t.Run("409 VMM-30101 adopts the VM FindVM returns and leaves failureReason empty", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, _ := setup(t, ctrl)

		found := vmmModels.NewVm()
		found.Name = ptr.To(vmName)
		found.ExtId = ptr.To(vmUUID)
		gomock.InOrder(
			mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil),
			mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return([]vmmModels.Vm{*found}, nil),
		)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(found, nil)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctxWithRequestID(), gomock.Any()).Return(nil, acceptedErr())

		vm, err := run(reconciler, rctx)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, vmUUID, ptr.Deref(vm.ExtId, ""))
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		cond := v1beta1conditions.Get(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionTrue, cond.Status)
	})

	t.Run("409 VMM-30101 with no VM sets failureReason and does not create again", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, _ := setup(t, ctrl)

		mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil).Times(2)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctxWithRequestID(), gomock.Any()).Return(nil, acceptedErr()).Times(1)

		vm, err := run(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		require.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *rctx.NutanixMachine.Status.FailureReason)
	})

	t.Run("child VMM-30102 sets failureReason without arming the create backoff", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, fakeClient := setup(t, ctrl)

		// Pre-create lookup, then the post-failure lookup for a partial VM.
		mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil).Times(2)
		mockCreateOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		mockCreateOp.EXPECT().UUID().Return(createTaskID).AnyTimes()
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctxWithRequestID(), gomock.Any()).Return(mockCreateOp, nil)
		mockConvergedClient.MockTasks.EXPECT().Get(ctxWithRequestID(), createTaskID).Return(&prismModels.Task{
			ExtId:         ptr.To(createTaskID),
			Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
			ErrorMessages: []prismErrors.AppMessage{{Code: ptr.To("VMM-10011"), Message: ptr.To("retryable")}},
		}, nil)
		failedStatus := prismModels.TASKSTATUS_FAILED
		// Subtask enrichment runs under its own timeout context.
		gomock.InOrder(
			mockConvergedClient.MockTasks.EXPECT().List(gomock.Not(ctx), gomock.Any()).Return([]prismModels.Task{{
				ExtId:                ptr.To("child-place-vm"),
				Status:               &failedStatus,
				OperationDescription: ptr.To("Place VM"),
				ErrorMessages:        []prismErrors.AppMessage{{Code: ptr.To("VMM-30102"), Message: ptr.To("invalid argument")}},
			}}, nil),
			mockConvergedClient.MockTasks.EXPECT().List(gomock.Not(ctx), gomock.Any()).Return([]prismModels.Task{}, nil),
		)

		vm, err := run(reconciler, rctx)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.ErrorContains(t, err, "invalid argument")
		require.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *rctx.NutanixMachine.Status.FailureReason)
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateFailureCountAnnotation])
		cond := v1beta1conditions.Get(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionFalse, cond.Status)
		assert.Equal(t, infrav1.VMProvisionedTaskFailed, cond.Reason)

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(rctx.NutanixMachine), persisted))
		assert.Empty(t, persisted.Annotations[VMCreateRetryAfterAnnotation])
	})
}

func TestNutanixMachineReconciler_powerOnVM_classifiesFailedSubtasks(t *testing.T) {
	const (
		vmName      = "test-vm"
		vmUUID      = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		powerOnTask = "power-on-task"
	)
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	oldNow := nowFunc
	nowFunc = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowFunc = oldNow })

	run := func(t *testing.T, childCode string) (*nctx.MachineContext, error) {
		t.Helper()
		ctrl := gomock.NewController(t)
		t.Cleanup(ctrl.Finish)

		mockConvergedClient := NewMockConvergedClient(ctrl)
		op := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		op.EXPECT().UUID().Return(powerOnTask).AnyTimes()
		op.EXPECT().Status().Return(converged.TaskStatusFailed).AnyTimes()
		op.EXPECT().Wait(ctx).Return(nil, &converged.TaskFailedError{
			TaskUUID: powerOnTask,
			Messages: []converged.PrismMessage{{Code: "VMM-10011", Message: "power on failed"}},
		})
		mockConvergedClient.MockVMs.EXPECT().PowerOnVM(ctx, vmUUID).Return(op, nil)
		failedStatus := prismModels.TASKSTATUS_FAILED
		gomock.InOrder(
			mockConvergedClient.MockTasks.EXPECT().List(gomock.Not(ctx), gomock.Any()).Return([]prismModels.Task{{
				ExtId:                ptr.To("child-place-vm"),
				Status:               &failedStatus,
				OperationDescription: ptr.To("Place VM"),
				ErrorMessages:        []prismErrors.AppMessage{{Code: ptr.To(childCode), Message: ptr.To("child failure")}},
			}}, nil),
			mockConvergedClient.MockTasks.EXPECT().List(gomock.Not(ctx), gomock.Any()).Return([]prismModels.Task{}, nil),
		)

		ntnxMachine := &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: "default"}}
		rctx := &nctx.MachineContext{
			Context:         ctx,
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}
		_, err := (&NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}).powerOnVM(rctx, vmUUID, vmName, nil)
		return rctx, err
	}

	t.Run("child VMM-30102 sets PowerOnError", func(t *testing.T) {
		rctx, err := run(t, "VMM-30102")
		require.Error(t, err)
		assert.ErrorContains(t, err, "child failure")
		require.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, powerOnErrorFailureReason, *rctx.NutanixMachine.Status.FailureReason)
	})

	t.Run("retriable child code leaves failureReason unset", func(t *testing.T) {
		rctx, err := run(t, "VMM-10011")
		require.Error(t, err)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.NotContains(t, rctx.NutanixMachine.Annotations, VMPowerOnCapacityFailureCountAnnotation)
	})

	t.Run("child VMM-34418 arms the power-on capacity budget", func(t *testing.T) {
		rctx, err := run(t, "VMM-34418")
		require.Error(t, err)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, powerOnCapacityRetryAfter, after)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, "1", rctx.NutanixMachine.Annotations[VMPowerOnCapacityFailureCountAnnotation])
		assert.Equal(t, fixedNow.Add(powerOnCapacityRetryAfter).UTC().Format(time.RFC3339),
			rctx.NutanixMachine.Annotations[VMPowerOnCapacityRetryAfterAnnotation])
		assert.NotContains(t, rctx.NutanixMachine.Annotations, GPUWaitFailureCountAnnotation)
	})
}

func TestNutanixMachineReconciler_powerOnVM_capacityBudget(t *testing.T) {
	const (
		vmName = "test-vm"
		vmUUID = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	)
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	oldNow := nowFunc
	nowFunc = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowFunc = oldNow })

	newRctx := func(t *testing.T, ctrl *gomock.Controller, annotations map[string]string) (*MockConvergedClientWrapper, *nctx.MachineContext, *NutanixMachineReconciler) {
		t.Helper()
		mockConvergedClient := NewMockConvergedClient(ctrl)
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: "default", Annotations: annotations},
		}
		fakeClient := newGetOrCreateVMFakeClient(t, ntnxMachine)
		rctx := &nctx.MachineContext{
			Context:         ctx,
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}
		return mockConvergedClient, rctx, &NutanixMachineReconciler{Client: fakeClient}
	}

	expectCapacityPowerOnFailure := func(t *testing.T, ctrl *gomock.Controller, mockConvergedClient *MockConvergedClientWrapper, code string) {
		t.Helper()
		op := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		op.EXPECT().UUID().Return("power-on-task").AnyTimes()
		op.EXPECT().Status().Return(converged.TaskStatusFailed).AnyTimes()
		op.EXPECT().Wait(ctx).Return(nil, &converged.TaskFailedError{
			TaskUUID: "power-on-task",
			Messages: []converged.PrismMessage{{Code: code, Message: "no schedulable host"}},
		})
		mockConvergedClient.MockVMs.EXPECT().PowerOnVM(ctx, vmUUID).Return(op, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).AnyTimes()
	}

	t.Run("VMM-34418 arms backoff without PowerOnError", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler := newRctx(t, ctrl, nil)
		expectCapacityPowerOnFailure(t, ctrl, mockConvergedClient, "VMM-34418")

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, powerOnCapacityRetryAfter, after)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, "1", rctx.NutanixMachine.Annotations[VMPowerOnCapacityFailureCountAnnotation])
		assert.Equal(t, fixedNow.Add(powerOnCapacityRetryAfter).UTC().Format(time.RFC3339),
			rctx.NutanixMachine.Annotations[VMPowerOnCapacityRetryAfterAnnotation])
		assert.ErrorContains(t, err, "capacity shortage (attempt 1/4)")
		cond := v1beta1conditions.Get(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, infrav1.PowerOnCapacityShortage, cond.Reason)
		assert.Contains(t, cond.Message, "attempt 1/4")
		assert.Contains(t, cond.Message, powerOnCapacityRetryAfter.String())
	})

	t.Run("GPU-spec machine with a non-GPU capacity code uses the capacity budget", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler := newRctx(t, ctrl, nil)
		rctx.NutanixMachine.Spec.GPUs = []infrav1.NutanixGPU{{Type: infrav1.NutanixGPUIdentifierDeviceID, DeviceID: ptr.To(int64(8757))}}
		expectCapacityPowerOnFailure(t, ctrl, mockConvergedClient, "VMM-34418")

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, powerOnCapacityRetryAfter, after)
		assert.Equal(t, "1", rctx.NutanixMachine.Annotations[VMPowerOnCapacityFailureCountAnnotation])
		assert.NotContains(t, rctx.NutanixMachine.Annotations, GPUWaitFailureCountAnnotation)
	})

	t.Run("failed backoff patch returns a non-delayed error and leaves failureReason unset", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient := NewMockConvergedClient(ctrl)
		rctx := &nctx.MachineContext{
			Context:         ctx,
			NutanixMachine:  &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}
		// The fake client has no NutanixMachine, so the backoff Patch fails.
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default"},
		})}
		expectCapacityPowerOnFailure(t, ctrl, mockConvergedClient, "VMM-34418")

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to persist power-on capacity backoff")
		_, ok := requeueAfterFromError(err)
		assert.False(t, ok)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.NotContains(t, rctx.NutanixMachine.Annotations, VMPowerOnCapacityFailureCountAnnotation)
	})

	t.Run("last capacity attempt sets PowerOnError", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler := newRctx(t, ctrl, map[string]string{
			VMPowerOnCapacityFailureCountAnnotation: strconv.Itoa(maxPowerOnCapacityAttempts - 1),
		})
		expectCapacityPowerOnFailure(t, ctrl, mockConvergedClient, "VMM-34418")

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		_, ok := requeueAfterFromError(err)
		assert.False(t, ok)
		require.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, powerOnErrorFailureReason, *rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, strconv.Itoa(maxPowerOnCapacityAttempts), rctx.NutanixMachine.Annotations[VMPowerOnCapacityFailureCountAnnotation])
		assert.NotContains(t, rctx.NutanixMachine.Annotations, VMPowerOnCapacityRetryAfterAnnotation)
		cond := v1beta1conditions.Get(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, infrav1.PowerOnCapacityShortage, cond.Reason)
		assert.Contains(t, cond.Message, "not retrying")
	})

	t.Run("skips Prism while capacity backoff is active", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		_, rctx, reconciler := newRctx(t, ctrl, map[string]string{
			VMPowerOnCapacityFailureCountAnnotation: "1",
			VMPowerOnCapacityRetryAfterAnnotation:   fixedNow.Add(time.Minute).Format(time.RFC3339),
		})

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, time.Minute, after)
	})

	t.Run("success clears the capacity budget", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler := newRctx(t, ctrl, map[string]string{
			VMPowerOnCapacityFailureCountAnnotation: "2",
			VMPowerOnCapacityRetryAfterAnnotation:   fixedNow.Add(-time.Minute).Format(time.RFC3339),
		})
		op := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		op.EXPECT().Wait(ctx).Return(nil, nil)
		mockConvergedClient.MockVMs.EXPECT().PowerOnVM(ctx, vmUUID).Return(op, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(&vmmModels.Vm{ExtId: ptr.To(vmUUID)}, nil)

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.NoError(t, err)
		assert.NotContains(t, rctx.NutanixMachine.Annotations, VMPowerOnCapacityFailureCountAnnotation)
		assert.NotContains(t, rctx.NutanixMachine.Annotations, VMPowerOnCapacityRetryAfterAnnotation)
	})
}

// The deferred Reconcile patch must persist an in-memory annotation removal even after
// an explicit patch in the same reconcile bumped the server-side resourceVersion.
func TestNutanixMachineReconciler_deferredPatchAfterExplicitPatch(t *testing.T) {
	ctx := context.Background()
	ntnxMachine := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-machine",
			Namespace: "default",
			Annotations: map[string]string{
				VMCreationTaskIDAnnotation:    "create-task",
				VMCreationRequestIDAnnotation: "request-id",
			},
		},
	}
	fakeClient := newGetOrCreateVMFakeClient(t, ntnxMachine)
	inMemory := &infrav1.NutanixMachine{}
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(ntnxMachine), inMemory))
	patchHelper, err := v1beta1patch.NewHelper(inMemory, fakeClient)
	require.NoError(t, err)

	reconciler := &NutanixMachineReconciler{Client: fakeClient}
	rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: inMemory}
	partial := vmmModels.NewVm()
	partial.ExtId = ptr.To("partial-vm-uuid")
	require.NoError(t, reconciler.recordVMIdentity(rctx, partial))
	clearVMCreationTaskID(inMemory)
	rctx.SetFailureStatus(createErrorFailureReason, errors.New("terminal create failure"))

	require.NoError(t, patchHelper.Patch(ctx, inMemory))

	persisted := &infrav1.NutanixMachine{}
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
	assert.NotContains(t, persisted.Annotations, VMCreationTaskIDAnnotation)
	assert.Equal(t, "request-id", persisted.Annotations[VMCreationRequestIDAnnotation])
	assert.Equal(t, "partial-vm-uuid", persisted.Status.VmUUID)
	require.NotNil(t, persisted.Status.FailureReason)
	assert.Equal(t, createErrorFailureReason, *persisted.Status.FailureReason)
}

func TestNutanixMachineReconciler_getOrCreateVM_honorsCreateBackoff(t *testing.T) {
	fixedNow := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	oldNow := nowFunc
	nowFunc = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowFunc = oldNow })

	t.Run("skips Prism create while backoff annotation is active", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-machine"
		mockConvergedClient := NewMockConvergedClient(ctrl)
		// FindVM by name returns empty list (no VM). CreateAsync must NOT be called.
		mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      vmName,
				Namespace: "default",
				Annotations: map[string]string{
					VMCreateRetryAfterAnnotation: fixedNow.Add(20 * time.Minute).Format(time.RFC3339),
				},
			},
		}
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}},
			ConvergedClient: mockConvergedClient.Client,
			PCVersion:       "pc.7.5.0.5",
		}

		reconciler := &NutanixMachineReconciler{}
		vm, err := reconciler.getOrCreateVM(rctx, nil, nil)
		require.Error(t, err)
		assert.Nil(t, vm)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, 20*time.Minute, after)
		assert.Empty(t, ntnxMachine.Annotations[VMCreationRequestIDAnnotation], "must not mint a request-id during backoff")
	})
}

func TestAddGuestCustomizationNilBootstrapRef(t *testing.T) {
	reconciler := &NutanixMachineReconciler{}
	rctx := &nctx.MachineContext{
		Context:        context.Background(),
		NutanixMachine: &infrav1.NutanixMachine{},
		Machine:        &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-machine"}},
	}

	err := reconciler.addGuestCustomizationToVM(rctx, vmmModels.NewVm())
	require.Error(t, err)

	err = reconciler.addGuestCustomizationToDeployParams(rctx, vmmModels.NewDeployVmFromVmProfileParams())
	require.Error(t, err)
}

// newGetOrCreateVMFakeClient builds a fake controller-runtime client seeded with the given
// NutanixMachine (status subresource enabled) so getOrCreateVM's patchMachine calls exercise the
// real v1beta1patch.Helper diffing/patching logic instead of a hand-rolled mock.
func newGetOrCreateVMFakeClient(t *testing.T, ntnxMachine *infrav1.NutanixMachine) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	require.NoError(t, capiv1beta2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(ntnxMachine).
		WithStatusSubresource(ntnxMachine).
		Build()
}

func TestNutanixMachineReconciler_getOrCreateVM(t *testing.T) {
	t.Run("should return existing VM when found by UUID", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		// Create NutanixMachine with VM UUID
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock clients
		mockConvergedClient := NewMockConvergedClient(ctrl)
		testProjectExtID := "test-project-ext-id"

		// Mock FindVM to return existing VM (already powered on)
		expectedVm := vmmModels.NewVm()
		expectedVm.Name = ptr.To(vmName)
		expectedVm.ExtId = ptr.To(vmUUID)
		expectedVm.PowerState = vmmModels.POWERSTATE_ON.Ref()
		expectedVm.Project = vmmModels.NewProjectReference()
		expectedVm.Project.ExtId = &testProjectExtID
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(expectedVm, nil)

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler with a fake client so the adoption path can persist identity.
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}

		// Test getOrCreateVM
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)

		// Verify results
		assert.NoError(t, err)
		assert.NotNil(t, vm)
		assert.Equal(t, vmName, *vm.Name)
		assert.Equal(t, vmUUID, *vm.ExtId)
		assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), ntnxMachine.Spec.ProviderID)
		assert.Equal(t, vmUUID, ntnxMachine.Status.VmUUID)
	})

	t.Run("should return existing VM when found by name", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		// Create NutanixMachine whose ProviderID still holds the template placeholder
		// (for example "nutanix://${CLUSTER_NAME}-m1") and has no VmUUID yet. No create-task
		// annotation is set, so FindVM adoption is allowed and must overwrite the placeholder
		// with the real VM UUID (for example after a missing-task fallback).
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: "nutanix://test-cluster-m1",
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock clients
		mockConvergedClient := NewMockConvergedClient(ctrl)
		testProjectExtID := "test-project-ext-id"

		// Mock FindVMByName (already powered on)
		expectedVM := vmmModels.NewVm()
		expectedVM.Name = ptr.To(vmName)
		expectedVM.ExtId = ptr.To(vmUUID)
		expectedVM.PowerState = vmmModels.POWERSTATE_ON.Ref()
		expectedVM.Project = vmmModels.NewProjectReference()
		expectedVM.Project.ExtId = &testProjectExtID
		mockConvergedClient.MockVMs.EXPECT().List(ctx, FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{*expectedVM}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(expectedVM, nil)

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler with a fake client so the adoption path can persist identity.
		fakeClient := newGetOrCreateVMFakeClient(t, ntnxMachine)
		reconciler := &NutanixMachineReconciler{Client: fakeClient}

		// Test getOrCreateVM
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)

		// Verify results
		assert.NoError(t, err)
		assert.NotNil(t, vm)
		assert.Equal(t, vmName, *vm.Name)
		// The placeholder ProviderID must be overwritten with the real VM UUID, and VmUUID set,
		// both in memory and durably via patchMachineCopy. Without this the CAPI Machine's
		// spec.providerID never matches a real node and the machine waits forever for a Node.
		assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), ntnxMachine.Spec.ProviderID)
		assert.Equal(t, vmUUID, ntnxMachine.Status.VmUUID)

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
		assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), persisted.Spec.ProviderID)
		assert.Equal(t, vmUUID, persisted.Status.VmUUID)
	})

	t.Run("should poll create task instead of adopting when VM is listed mid-create", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "create-task-uuid"
		testProjectExtID := "test-project-ext-id"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationTaskIDAnnotation: taskUUID,
				},
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: "nutanix://test-cluster-m1",
			},
		}

		listedVM := vmmModels.NewVm()
		listedVM.Name = ptr.To(vmName)
		listedVM.ExtId = ptr.To(vmUUID)
		listedVM.PowerState = vmmModels.POWERSTATE_ON.Ref()
		listedVM.Project = vmmModels.NewProjectReference()
		listedVM.Project.ExtId = &testProjectExtID

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().List(ctx, FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{*listedVM}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(listedVM, nil)
		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_RUNNING),
		}, nil)

		rctx := &nctx.MachineContext{
			Context: ctx,
			Machine: &capiv1beta2.Machine{
				ObjectMeta: metav1.ObjectMeta{Name: vmName},
			},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}

		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)
		require.Error(t, err)
		assert.True(t, isVMCreationInProgress(err))
		assert.Nil(t, vm)
		assert.Equal(t, "nutanix://test-cluster-m1", ntnxMachine.Spec.ProviderID)
		assert.Empty(t, ntnxMachine.Status.VmUUID)
		assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
		assert.Nil(t, ntnxMachine.Status.FailureReason)
	})

	t.Run("should adopt listed VM after create task failed", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID := "create-task-uuid"
		testProjectExtID := "test-project-ext-id"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationTaskIDAnnotation: taskUUID,
				},
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: "nutanix://test-cluster-m1",
			},
		}

		listedVM := vmmModels.NewVm()
		listedVM.Name = ptr.To(vmName)
		listedVM.ExtId = ptr.To(vmUUID)
		listedVM.PowerState = vmmModels.POWERSTATE_ON.Ref()
		listedVM.Project = vmmModels.NewProjectReference()
		listedVM.Project.ExtId = &testProjectExtID

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockVMs.EXPECT().List(ctx, FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{*listedVM}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(listedVM, nil)
		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_FAILED),
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil)

		rctx := &nctx.MachineContext{
			Context: ctx,
			Machine: &capiv1beta2.Machine{
				ObjectMeta: metav1.ObjectMeta{Name: vmName},
			},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}

		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), ntnxMachine.Spec.ProviderID)
		assert.Equal(t, vmUUID, ntnxMachine.Status.VmUUID)
		assert.Empty(t, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
		assert.Nil(t, ntnxMachine.Status.FailureReason)
	})

	t.Run("should return existing VM even when it is powered off", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				ProviderID: fmt.Sprintf("nutanix://%s", vmUUID),
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		testProjectExtID := "test-project-ext-id"

		// Mock FindVM to return existing VM that is OFF
		existingVm := vmmModels.NewVm()
		existingVm.Name = ptr.To(vmName)
		existingVm.ExtId = ptr.To(vmUUID)
		existingVm.PowerState = vmmModels.POWERSTATE_OFF.Ref()
		existingVm.Project = vmmModels.NewProjectReference()
		existingVm.Project.ExtId = &testProjectExtID
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(existingVm, nil)
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)

		assert.NoError(t, err)
		assert.NotNil(t, vm)
		assert.Equal(t, vmName, *vm.Name)
		assert.Equal(t, vmUUID, *vm.ExtId)
		assert.Equal(t, vmmModels.POWERSTATE_OFF, *vm.PowerState)
	})

	t.Run("should return error when FindVM fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"

		// Create NutanixMachine
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock clients
		mockConvergedClient := NewMockConvergedClient(ctrl)

		// Mock FindVM to return error
		mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return(nil, errors.New("API error"))

		// Create machine context
		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test getOrCreateVM
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)

		// Verify results
		assert.Error(t, err)
		assert.Nil(t, vm)
		assert.Contains(t, err.Error(), "API error")
	})

	t.Run("should create VM when not found", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		peUUID := "00056024-f4f2-a6f6-0000-00000000e7f4"
		subnetUUID := "b8c6d9f0-4c5e-4c5e-8c5e-4c5e4c5e4c5e"
		imageUUID := "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4c5e4"
		clusterName := "test-cluster"
		projectUUID := "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4cabc"
		projectName := "test-project"

		// Create NutanixMachine with required specs
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				VCPUSockets:    2,
				VCPUsPerSocket: 1,
				MemorySize:     resource.MustParse("4Gi"),
				SystemDiskSize: resource.MustParse("40Gi"),
				BootType:       infrav1.NutanixBootTypeLegacy,
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierName,
					Name: &projectName,
				},
				Image: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &imageUUID,
				},
				Cluster: infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &peUUID,
				},
				Subnets: []infrav1.NutanixResourceIdentifier{
					{
						Type: infrav1.NutanixIdentifierUUID,
						UUID: &subnetUUID,
					},
				},
				BootstrapRef: &corev1.ObjectReference{
					Kind:      infrav1.NutanixMachineBootstrapRefKindSecret,
					Name:      "bootstrap-secret",
					Namespace: "default",
				},
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: "v1.28.0",
			},
			// SystemUUID is not set initially - it only gets set after the VM is created
			// and the node reports its SystemUUID. For this test, we're creating a new VM.
		}

		cluster := &capiv1beta2.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
			// Pre-set so markClusterCategoryCreated short-circuits; the k8s mock
			// client isn't configured to handle the cluster status Patch path.
			Status: infrav1.NutanixClusterStatus{
				Conditions: capiv1beta1.Conditions{
					{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue},
				},
			},
		}

		// Create mock clients
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockV3Client := mocknutanixv3.NewMockService(ctrl)
		v3Client := &prismclientv3.Client{V3: mockV3Client}

		// Mock FindVM to return nil (VM not found)
		// Since SystemUUID is not set, FindVMByName is called - return empty list
		mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)

		// Mock PE resolution via the project's resource group (called by
		// GetSubnetAndPEUUIDs -> GetPEUUID -> resolvePEFromResourceGroup). With a
		// resource group, the PE must be looked up from the resource group's placement
		// targets instead of the cluster-wide Clusters.Get API.
		mockConvergedClient.MockResourceGroups.EXPECT().ListPrismElements(ctx, "rg-uuid").Return(
			[]converged.PrismElementInfo{
				{ExtId: peUUID, Name: "pe_cluster"},
			}, nil)

		// Mock GetSubnet (called by GetSubnetAndPEUUIDs -> GetSubnetUUID)
		mockConvergedClient.MockSubnets.EXPECT().Get(ctx, subnetUUID).Return(&subnetModels.Subnet{
			ExtId: &subnetUUID,
		}, nil)

		// Mock category operations (called by getMachineCategoryIdentifiers and GetOrCreateCategories)
		categoryExtId := "category-ext-id"
		createdCategory := &prismModels.Category{
			ExtId: &categoryExtId,
			Key:   ptr.To(infrav1.DefaultCAPICategoryKeyForName),
			Value: ptr.To(clusterName),
		}
		// First call to List returns empty (doesn't exist), subsequent calls return the created category
		gomock.InOrder(
			mockConvergedClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Category{}, nil),
			mockConvergedClient.MockCategories.EXPECT().Create(ctx, gomock.Any()).Return(createdCategory, nil),
			mockConvergedClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Category{*createdCategory}, nil).AnyTimes(),
		)

		// Mock GetImage (called by getDiskList -> getSystemDisk)
		mockConvergedClient.MockImages.EXPECT().Get(ctx, imageUUID).Return(&imageModels.Image{
			ExtId: &imageUUID,
		}, nil)

		// Mock Tasks.List calls in order:
		// 1. ImageMarkedForDeletion check returns empty
		// 2. GetTaskUUIDFromVM after VM creation returns task with UUID
		mockConvergedClient.MockTasks.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Task{}, nil)

		// Mock CreateVM (async + wait)
		createdVM := vmmModels.NewVm()
		createdVM.Name = ptr.To(vmName)
		createdVM.ExtId = ptr.To(vmUUID)
		// getOrCreateVM wraps ctx with v4Converged.WithRequestID for the vm-creation-request-id
		// idempotency key. Assert the wrapped context is what reaches CreateAsync, so a change
		// that passes the plain ctx (and silently drops the key) fails here.
		mockCreateOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		mockCreateOp.EXPECT().UUID().Return("create-task-uuid").AnyTimes()
		mockCreateOp.EXPECT().Wait(gomock.Any()).Return([]*vmmModels.Vm{createdVM}, nil)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctxWithRequestID(), gomock.Any()).Return(mockCreateOp, nil)
		// createAndWaitForVM checks the create task status once before resolving the VM.
		mockConvergedClient.MockTasks.EXPECT().Get(ctxWithRequestID(), "create-task-uuid").Return(&prismModels.Task{
			ExtId:  ptr.To("create-task-uuid"),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)

		// Create machine context (PC 7.5 uses V3 project API, so ListAllProject mock is used)
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Cluster:         cluster,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			NutanixClient:   v3Client,
			ConvergedClient: mockConvergedClient.Client,
			PCVersion:       "pc.7.5.0.5",
		}

		// Use a real fake client (not a gomock) so getOrCreateVM's chain of patchMachine
		// calls (via getOrMintVMCreationRequestID and syncVmUUID) exercise the actual
		// v1beta1patch.Helper diffing/patching logic, including the status subresource -
		// a hand-rolled Status()/Patch() mock would need to reimplement that logic to be
		// trustworthy, and would silently stop testing anything the moment it diverged.
		bootstrapSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret",
				Namespace: "default",
			},
			Data: map[string][]byte{
				"value": []byte("#!/bin/bash\necho 'bootstrap'"),
			},
		}

		// Create a scheme with the necessary types registered
		scheme := runtime.NewScheme()
		_ = infrav1.AddToScheme(scheme)
		_ = capiv1beta2.AddToScheme(scheme)
		_ = corev1.AddToScheme(scheme)

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(ntnxMachine, bootstrapSecret).
			WithStatusSubresource(ntnxMachine).
			Build()

		// Create reconciler with fake client
		reconciler := &NutanixMachineReconciler{
			Client: fakeClient,
		}

		// Test getOrCreateVM - use the project UUID from the test setup, with a
		// resolved resource group so PE resolution goes through the project-scoped path.
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &projectUUID, Name: &projectName}, &projectModels.ResourceGroup{ExtId: ptr.To("rg-uuid")})
		// Verify results
		if err != nil {
			t.Fatalf("getOrCreateVM failed with error: %v", err)
		}
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, vmName, *vm.Name)
		assert.Equal(t, vmUUID, *vm.ExtId)
		assert.Equal(t, vmUUID, ntnxMachine.Status.VmUUID)
		// The providerID should be set using the actual VM UUID
		assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), ntnxMachine.Spec.ProviderID)

		// Re-fetch independently to confirm the request ID, VmUUID and providerID were
		// actually durably persisted via patchMachine, not just mutated on the in-memory
		// object (which would still show these values even if the underlying patch calls
		// silently computed an empty diff and never reached the server).
		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
		assert.Equal(t, vmUUID, persisted.Status.VmUUID)
		assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), persisted.Spec.ProviderID)
		assert.NotEmpty(t, persisted.Annotations[VMCreationRequestIDAnnotation])
	})

	t.Run("should return retryable error without failing the machine when created VM has nil ExtId", func(t *testing.T) {
		// Regression test for the resource-leak guard: if PC creates the VM but the
		// response carries a nil ExtId, getOrCreateVM must NOT set a terminal failure
		// status. reconcileNormal skips machines with a failure status, which would
		// orphan (leak) the VM that already exists in PC. Instead it returns a
		// retryable error so the next reconcile adopts the VM by name.
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		peUUID := "00056024-f4f2-a6f6-0000-00000000e7f4"
		subnetUUID := "b8c6d9f0-4c5e-4c5e-8c5e-4c5e4c5e4c5e"
		imageUUID := "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4c5e4"
		clusterName := "test-cluster"
		projectUUID := "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4cabc"
		projectName := "test-project"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				VCPUSockets:    2,
				VCPUsPerSocket: 1,
				MemorySize:     resource.MustParse("4Gi"),
				SystemDiskSize: resource.MustParse("40Gi"),
				BootType:       infrav1.NutanixBootTypeLegacy,
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierName,
					Name: &projectName,
				},
				Image: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &imageUUID,
				},
				Cluster: infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &peUUID,
				},
				Subnets: []infrav1.NutanixResourceIdentifier{
					{
						Type: infrav1.NutanixIdentifierUUID,
						UUID: &subnetUUID,
					},
				},
				BootstrapRef: &corev1.ObjectReference{
					Kind:      infrav1.NutanixMachineBootstrapRefKindSecret,
					Name:      "bootstrap-secret",
					Namespace: "default",
				},
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: "v1.28.0",
			},
		}

		cluster := &capiv1beta2.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
			Status: infrav1.NutanixClusterStatus{
				Conditions: capiv1beta1.Conditions{
					{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue},
				},
			},
		}

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockV3Client := mocknutanixv3.NewMockService(ctrl)
		v3Client := &prismclientv3.Client{V3: mockV3Client}

		// FindVMByName returns empty (VM not found) so creation proceeds.
		mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)

		mockConvergedClient.MockResourceGroups.EXPECT().ListPrismElements(ctx, "rg-uuid").Return(
			[]converged.PrismElementInfo{
				{ExtId: peUUID, Name: "pe_cluster"},
			}, nil)

		mockConvergedClient.MockSubnets.EXPECT().Get(ctx, subnetUUID).Return(&subnetModels.Subnet{
			ExtId: &subnetUUID,
		}, nil)

		categoryExtId := "category-ext-id"
		createdCategory := &prismModels.Category{
			ExtId: &categoryExtId,
			Key:   ptr.To(infrav1.DefaultCAPICategoryKeyForName),
			Value: ptr.To(clusterName),
		}
		gomock.InOrder(
			mockConvergedClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Category{}, nil),
			mockConvergedClient.MockCategories.EXPECT().Create(ctx, gomock.Any()).Return(createdCategory, nil),
			mockConvergedClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Category{*createdCategory}, nil).AnyTimes(),
		)

		mockConvergedClient.MockImages.EXPECT().Get(ctx, imageUUID).Return(&imageModels.Image{
			ExtId: &imageUUID,
		}, nil)

		mockConvergedClient.MockTasks.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Task{}, nil)

		// The VM is created in PC but the response carries a nil ExtId.
		createdVM := vmmModels.NewVm()
		createdVM.Name = ptr.To(vmName)
		createdVM.ExtId = nil
		mockCreateOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		mockCreateOp.EXPECT().UUID().Return("create-task-uuid").AnyTimes()
		mockCreateOp.EXPECT().Wait(gomock.Any()).Return([]*vmmModels.Vm{createdVM}, nil)
		mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctxWithRequestID(), gomock.Any()).Return(mockCreateOp, nil)
		mockConvergedClient.MockTasks.EXPECT().Get(ctxWithRequestID(), "create-task-uuid").Return(&prismModels.Task{
			ExtId:  ptr.To("create-task-uuid"),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
		}, nil)

		rctx := &nctx.MachineContext{
			Context:         ctx,
			Cluster:         cluster,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			NutanixClient:   v3Client,
			ConvergedClient: mockConvergedClient.Client,
			PCVersion:       "pc.7.5.0.5",
		}

		bootstrapSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret",
				Namespace: "default",
			},
			Data: map[string][]byte{
				"value": []byte("#!/bin/bash\necho 'bootstrap'"),
			},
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

		reconciler := &NutanixMachineReconciler{
			Client: fakeClient,
		}

		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &projectUUID, Name: &projectName}, &projectModels.ResourceGroup{ExtId: ptr.To("rg-uuid")})

		// A nil ExtId must surface as a (retryable) error and no VM.
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Contains(t, err.Error(), "nil VM or ExtId")

		// Critically, the machine must NOT be marked as terminally failed, otherwise
		// reconcileNormal would never retry and the created VM would leak in PC.
		assert.Nil(t, ntnxMachine.Status.FailureReason, "machine must not be marked failed on nil ExtId")
		assert.Nil(t, ntnxMachine.Status.FailureMessage, "machine must not be marked failed on nil ExtId")

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
		assert.Nil(t, persisted.Status.FailureReason)
		assert.Nil(t, persisted.Status.FailureMessage)
	})

	t.Run("should set failure status when category lookup returns not found", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		peUUID := "00056024-f4f2-a6f6-0000-00000000e7f4"
		subnetUUID := "b8c6d9f0-4c5e-4c5e-8c5e-4c5e4c5e4c5e"
		imageUUID := "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4c5e4"
		clusterName := "test-cluster"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				VCPUSockets:    2,
				VCPUsPerSocket: 1,
				MemorySize:     resource.MustParse("4Gi"),
				SystemDiskSize: resource.MustParse("40Gi"),
				BootType:       infrav1.NutanixBootTypeLegacy,
				Image: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &imageUUID,
				},
				Cluster: infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &peUUID,
				},
				Subnets: []infrav1.NutanixResourceIdentifier{
					{
						Type: infrav1.NutanixIdentifierUUID,
						UUID: &subnetUUID,
					},
				},
				BootstrapRef: &corev1.ObjectReference{
					Kind:      infrav1.NutanixMachineBootstrapRefKindSecret,
					Name:      "bootstrap-secret",
					Namespace: "default",
				},
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: "v1.28.0",
			},
		}

		cluster := &capiv1beta2.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
			// Pre-set so markClusterCategoryCreationFailed short-circuits; the
			// reconciler here has no k8s client to patch the cluster status.
			Status: infrav1.NutanixClusterStatus{
				Conditions: capiv1beta1.Conditions{
					{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue},
				},
			},
		}

		mockConvergedClient := NewMockConvergedClient(ctrl)

		// VM not found, proceed to create flow.
		mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockClusters.EXPECT().Get(ctx, peUUID).Return(&clustermgmtconfig.Cluster{
			ExtId: &peUUID,
		}, nil)
		mockConvergedClient.MockSubnets.EXPECT().Get(ctx, subnetUUID).Return(&subnetModels.Subnet{
			ExtId: &subnetUUID,
		}, nil)
		mockConvergedClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return(nil,
			&converged.APIError{Kind: converged.ErrNotFound, Message: "category not found"},
		).AnyTimes()

		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Cluster:         cluster,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Mock Kubernetes client for the vm-creation-request-id annotation patch
		// getOrMintVMCreationRequestID issues before the create flow proceeds.
		mockK8sClient := mockctlclient.NewMockClient(ctrl)
		scheme := runtime.NewScheme()
		_ = infrav1.AddToScheme(scheme)
		_ = capiv1beta2.AddToScheme(scheme)
		mockK8sClient.EXPECT().Scheme().Return(scheme).AnyTimes()
		mockK8sClient.EXPECT().Patch(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

		reconciler := &NutanixMachineReconciler{Client: mockK8sClient}
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)

		require.Error(t, err)
		assert.Nil(t, vm)
		require.NotNil(t, ntnxMachine.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *ntnxMachine.Status.FailureReason)
		require.NotNil(t, ntnxMachine.Status.FailureMessage)
		assert.Contains(t, *ntnxMachine.Status.FailureMessage, "category spec")
	})

	t.Run("should not set failure status when category lookup returns internal error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		peUUID := "00056024-f4f2-a6f6-0000-00000000e7f4"
		subnetUUID := "b8c6d9f0-4c5e-4c5e-8c5e-4c5e4c5e4c5e"
		imageUUID := "c5e4c5e4-c5e4-c5e4-c5e4-c5e4c5e4c5e4"
		clusterName := "test-cluster"

		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				VCPUSockets:    2,
				VCPUsPerSocket: 1,
				MemorySize:     resource.MustParse("4Gi"),
				SystemDiskSize: resource.MustParse("40Gi"),
				BootType:       infrav1.NutanixBootTypeLegacy,
				Image: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &imageUUID,
				},
				Cluster: infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &peUUID,
				},
				Subnets: []infrav1.NutanixResourceIdentifier{
					{
						Type: infrav1.NutanixIdentifierUUID,
						UUID: &subnetUUID,
					},
				},
				BootstrapRef: &corev1.ObjectReference{
					Kind:      infrav1.NutanixMachineBootstrapRefKindSecret,
					Name:      "bootstrap-secret",
					Namespace: "default",
				},
			},
		}

		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Spec: capiv1beta2.MachineSpec{
				Version: "v1.28.0",
			},
		}

		cluster := &capiv1beta2.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: "default",
			},
			// Pre-set so markClusterCategoryCreationFailed short-circuits; the
			// reconciler here has no k8s client to patch the cluster status.
			Status: infrav1.NutanixClusterStatus{
				Conditions: capiv1beta1.Conditions{
					{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue},
				},
			},
		}

		mockConvergedClient := NewMockConvergedClient(ctrl)

		// VM not found, proceed to create flow.
		mockConvergedClient.MockVMs.EXPECT().List(ctx, gomock.Any()).Return([]vmmModels.Vm{}, nil)
		mockConvergedClient.MockClusters.EXPECT().Get(ctx, peUUID).Return(&clustermgmtconfig.Cluster{
			ExtId: &peUUID,
		}, nil)
		mockConvergedClient.MockSubnets.EXPECT().Get(ctx, subnetUUID).Return(&subnetModels.Subnet{
			ExtId: &subnetUUID,
		}, nil)
		mockConvergedClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return(nil,
			&converged.APIError{Kind: converged.ErrInternal, Message: "pc internal error"},
		).AnyTimes()

		testProjectExtID := "test-project-ext-id"
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Cluster:         cluster,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Mock Kubernetes client for the vm-creation-request-id annotation patch
		// getOrMintVMCreationRequestID issues before the create flow proceeds.
		mockK8sClient := mockctlclient.NewMockClient(ctrl)
		scheme := runtime.NewScheme()
		_ = infrav1.AddToScheme(scheme)
		_ = capiv1beta2.AddToScheme(scheme)
		mockK8sClient.EXPECT().Scheme().Return(scheme).AnyTimes()
		mockK8sClient.EXPECT().Patch(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

		reconciler := &NutanixMachineReconciler{Client: mockK8sClient}
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)

		require.Error(t, err)
		assert.Nil(t, vm)
		assert.Nil(t, ntnxMachine.Status.FailureReason)
		assert.Nil(t, ntnxMachine.Status.FailureMessage)
	})
}

func TestNutanixMachineReconciler_gpuTakenAfterList(t *testing.T) {
	const (
		vmName   = "test-vm"
		vmUUID   = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		taskUUID = "create-task-uuid"
	)
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	oldNow := nowFunc
	nowFunc = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowFunc = oldNow })
	ctx := context.Background()

	gpuTaskErr := fmt.Errorf("failed to create VM %s: %w", vmName, &converged.TaskFailedError{
		TaskUUID: taskUUID,
		Messages: []converged.PrismMessage{{Code: "VMM-30804", Message: "insufficient GPU resources"}},
	})
	newRctx := func(t *testing.T, ctrl *gomock.Controller, annotations map[string]string) (*MockConvergedClientWrapper, *nctx.MachineContext, *NutanixMachineReconciler, client.Client) {
		t.Helper()
		mockConvergedClient := NewMockConvergedClient(ctrl)
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: "default", Annotations: annotations},
			Spec: infrav1.NutanixMachineSpec{
				GPUs: []infrav1.NutanixGPU{{Type: infrav1.NutanixGPUIdentifierDeviceID, DeviceID: ptr.To(int64(8757))}},
			},
		}
		fakeClient := newGetOrCreateVMFakeClient(t, ntnxMachine)
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: "default"}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}
		return mockConvergedClient, rctx, &NutanixMachineReconciler{Client: fakeClient}, fakeClient
	}

	t.Run("create task VMM-30804 arms the GPU wait and drops the create ids", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, fakeClient := newRctx(t, ctrl, map[string]string{
			VMCreationRequestIDAnnotation: "request-id",
			VMCreationTaskIDAnnotation:    taskUUID,
		})
		mockConvergedClient.MockVMs.EXPECT().List(ctx, FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{}, nil)

		vm, err := reconciler.handleFailedVMCreate(rctx, gpuTaskErr, nil)
		require.Error(t, err)
		assert.Nil(t, vm)
		assert.True(t, services.IsNoAvailableGPUs(err))
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, gpuWaitRetryAfter, after)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		cond := v1beta1conditions.Get(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, infrav1.NoAvailableGPUs, cond.Reason)

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(rctx.NutanixMachine), persisted))
		for _, m := range []*infrav1.NutanixMachine{rctx.NutanixMachine, persisted} {
			assert.Equal(t, "1", m.Annotations[GPUWaitFailureCountAnnotation])
			assert.Equal(t, fixedNow.Add(gpuWaitRetryAfter).Format(time.RFC3339), m.Annotations[GPUWaitRetryAfterAnnotation])
			assert.NotContains(t, m.Annotations, VMCreationRequestIDAnnotation)
			assert.NotContains(t, m.Annotations, VMCreationTaskIDAnnotation)
			assert.Empty(t, m.Annotations[VMCreateFailureCountAnnotation], "GPU waits do not use the create retry budget")
		}
	})

	t.Run("create task VMM-30804 on the last GPU attempt sets CreateError", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, _ := newRctx(t, ctrl, map[string]string{
			VMCreationTaskIDAnnotation:    taskUUID,
			GPUWaitFailureCountAnnotation: strconv.Itoa(maxGPUWaitAttempts - 1),
		})
		mockConvergedClient.MockVMs.EXPECT().List(ctx, FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{}, nil)

		_, err := reconciler.handleFailedVMCreate(rctx, gpuTaskErr, nil)
		require.Error(t, err)
		_, ok := requeueAfterFromError(err)
		assert.False(t, ok)
		require.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *rctx.NutanixMachine.Status.FailureReason)
		assert.NotContains(t, rctx.NutanixMachine.Annotations, VMCreationTaskIDAnnotation)
	})

	t.Run("power-on VMM-30804 waits for a GPU without PowerOnError", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, _ := newRctx(t, ctrl, nil)
		mockConvergedClient.MockVMs.EXPECT().PowerOnVM(ctx, vmUUID).Return(nil, &converged.APIError{
			StatusCode:   400,
			PrismMessage: []converged.PrismMessage{{Code: "VMM-30804", Message: "insufficient GPU resources"}},
		})

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, gpuWaitRetryAfter, after)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, "1", rctx.NutanixMachine.Annotations[GPUWaitFailureCountAnnotation])
	})

	powerOnPCIeShortage := func(ctrl *gomock.Controller, mockConvergedClient *MockConvergedClientWrapper) {
		op := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		op.EXPECT().UUID().Return("power-on-task").AnyTimes()
		op.EXPECT().Status().Return(converged.TaskStatusFailed).AnyTimes()
		op.EXPECT().Wait(ctx).Return(nil, &converged.TaskFailedError{
			TaskUUID: "power-on-task",
			Messages: []converged.PrismMessage{{
				Code:       "VMM-31304",
				ErrorGroup: "RESOURCE_SHORTAGE_ERROR",
				Message:    "Failed to perform the operation power on on the VM with UUID " + vmUUID + " due to insufficient available PCIe devices.",
			}},
		})
		mockConvergedClient.MockVMs.EXPECT().PowerOnVM(ctx, vmUUID).Return(op, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).AnyTimes()
	}

	t.Run("power-on task VMM-31304 waits for a GPU", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, _ := newRctx(t, ctrl, nil)
		powerOnPCIeShortage(ctrl, mockConvergedClient)

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, gpuWaitRetryAfter, after)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, "1", rctx.NutanixMachine.Annotations[GPUWaitFailureCountAnnotation])
	})

	t.Run("power-on task VMM-31304 without GPUs in the spec arms the capacity budget", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, _ := newRctx(t, ctrl, nil)
		rctx.NutanixMachine.Spec.GPUs = nil
		powerOnPCIeShortage(ctrl, mockConvergedClient)

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, powerOnCapacityRetryAfter, after)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		// Not a GPU-spec machine, so no GPU wait; capacity budget is used instead.
		assert.NotContains(t, rctx.NutanixMachine.Annotations, GPUWaitFailureCountAnnotation)
		assert.Equal(t, "1", rctx.NutanixMachine.Annotations[VMPowerOnCapacityFailureCountAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateFailureCountAnnotation], "capacity power-on does not use the create budget")
	})

	t.Run("power-on VMM-30804 on the last GPU attempt sets PowerOnError", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, _ := newRctx(t, ctrl, map[string]string{
			GPUWaitFailureCountAnnotation: strconv.Itoa(maxGPUWaitAttempts - 1),
		})
		mockConvergedClient.MockVMs.EXPECT().PowerOnVM(ctx, vmUUID).Return(nil, &converged.APIError{
			StatusCode:   400,
			PrismMessage: []converged.PrismMessage{{Code: "VMM-30804", Message: "insufficient GPU resources"}},
		})

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		require.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, powerOnErrorFailureReason, *rctx.NutanixMachine.Status.FailureReason)
	})

	t.Run("power-on skips Prism while the GPU wait is active", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		_, rctx, reconciler, _ := newRctx(t, ctrl, map[string]string{
			GPUWaitFailureCountAnnotation: "1",
			GPUWaitRetryAfterAnnotation:   fixedNow.Add(time.Minute).Format(time.RFC3339),
		})

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.Error(t, err)
		after, ok := requeueAfterFromError(err)
		require.True(t, ok)
		assert.Equal(t, time.Minute, after)
	})

	t.Run("power-on success clears the GPU wait count", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler, _ := newRctx(t, ctrl, map[string]string{
			GPUWaitFailureCountAnnotation: "2",
		})
		op := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
		op.EXPECT().Wait(ctx).Return(nil, nil)
		mockConvergedClient.MockVMs.EXPECT().PowerOnVM(ctx, vmUUID).Return(op, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(&vmmModels.Vm{ExtId: ptr.To(vmUUID)}, nil)

		_, err := reconciler.powerOnVM(rctx, vmUUID, vmName, nil)
		require.NoError(t, err)
		assert.NotContains(t, rctx.NutanixMachine.Annotations, GPUWaitFailureCountAnnotation)
	})

	t.Run("a successful GPU list keeps the count and clears the expired wait", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		_, rctx, reconciler, _ := newRctx(t, ctrl, map[string]string{
			GPUWaitFailureCountAnnotation: "2",
			GPUWaitRetryAfterAnnotation:   fixedNow.Add(-time.Minute).Format(time.RFC3339),
		})

		require.NoError(t, reconciler.clearGPUWaitRetryAfter(rctx))
		assert.Equal(t, "2", rctx.NutanixMachine.Annotations[GPUWaitFailureCountAnnotation])
		assert.NotContains(t, rctx.NutanixMachine.Annotations, GPUWaitRetryAfterAnnotation)
	})
}

func Test_handleGPUListError(t *testing.T) {
	fixedNow := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	oldNow := nowFunc
	nowFunc = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowFunc = oldNow })

	newStored := func(annotations map[string]string) *infrav1.NutanixMachine {
		return &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-machine",
				Namespace:   "default",
				Annotations: annotations,
			},
		}
	}

	t.Run("no available GPUs arms durable backoff and leaves failureReason unset", func(t *testing.T) {
		ctx := context.Background()
		stored := newStored(nil)
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: live}
		gpuErr := fmt.Errorf("%w matching name \"busy-gpu\"", services.ErrNoAvailableGPUs)

		err := reconciler.handleGPUListError(rctx, "test-vm", gpuErr)

		require.Error(t, err)
		assert.True(t, services.IsNoAvailableGPUs(err))
		after, ok := requeueAfterFromError(err)
		assert.True(t, ok)
		assert.Equal(t, gpuWaitRetryAfter, after)
		assert.Nil(t, live.Status.FailureReason)
		assert.Nil(t, live.Status.FailureMessage)
		assert.Equal(t, "1", live.Annotations[GPUWaitFailureCountAnnotation])
		assert.Equal(t, fixedNow.Add(gpuWaitRetryAfter).UTC().Format(time.RFC3339), live.Annotations[GPUWaitRetryAfterAnnotation])
		cond := v1beta1conditions.Get(live, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionFalse, cond.Status)
		assert.Equal(t, infrav1.NoAvailableGPUs, cond.Reason)
		assert.Equal(t, capiv1beta1.ConditionSeverityWarning, cond.Severity)
		assert.Contains(t, cond.Message, "attempt 1/4")

		persisted := &infrav1.NutanixMachine{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-machine"}, persisted))
		assert.Equal(t, "1", persisted.Annotations[GPUWaitFailureCountAnnotation])
		assert.Equal(t, fixedNow.Add(gpuWaitRetryAfter).UTC().Format(time.RFC3339), persisted.Annotations[GPUWaitRetryAfterAnnotation])
	})

	t.Run("exhausted GPU wait sets failureReason", func(t *testing.T) {
		ctx := context.Background()
		stored := newStored(map[string]string{
			GPUWaitFailureCountAnnotation: strconv.Itoa(maxGPUWaitAttempts - 1),
		})
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: live}

		err := reconciler.handleGPUListError(rctx, "test-vm", services.ErrNoAvailableGPUs)

		require.Error(t, err)
		_, ok := requeueAfterFromError(err)
		assert.False(t, ok)
		require.NotNil(t, live.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *live.Status.FailureReason)
		assert.Equal(t, strconv.Itoa(maxGPUWaitAttempts), live.Annotations[GPUWaitFailureCountAnnotation])
		assert.Empty(t, live.Annotations[GPUWaitRetryAfterAnnotation])
		cond := v1beta1conditions.Get(live, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, infrav1.NoAvailableGPUs, cond.Reason)
		assert.Contains(t, cond.Message, "not retrying")
	})

	t.Run("terminal GPU error sets failureReason and clears wait annotations", func(t *testing.T) {
		ctx := context.Background()
		stored := newStored(map[string]string{
			GPUWaitFailureCountAnnotation: "2",
			GPUWaitRetryAfterAnnotation:   fixedNow.Add(time.Hour).Format(time.RFC3339),
		})
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: live}

		err := reconciler.handleGPUListError(rctx, "test-vm", services.NewTerminalError("no GPUs matching name \"missing\""))

		require.Error(t, err)
		require.NotNil(t, live.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *live.Status.FailureReason)
		assert.Empty(t, live.Annotations[GPUWaitFailureCountAnnotation])
		assert.Empty(t, live.Annotations[GPUWaitRetryAfterAnnotation])
	})

	t.Run("transient API error leaves failureReason unset", func(t *testing.T) {
		ctx := context.Background()
		stored := newStored(nil)
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()

		live := stored.DeepCopy()
		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixMachine: live}

		err := reconciler.handleGPUListError(rctx, "test-vm", errors.New("timeout awaiting headers"))

		require.Error(t, err)
		assert.Nil(t, live.Status.FailureReason)
	})
}

func Test_errIfGPUWaitBackoffActive(t *testing.T) {
	fixedNow := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	oldNow := nowFunc
	nowFunc = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowFunc = oldNow })

	t.Run("returns delayed error while backoff is active", func(t *testing.T) {
		rctx := &nctx.MachineContext{
			Context: context.Background(),
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						GPUWaitRetryAfterAnnotation: fixedNow.Add(2 * time.Minute).Format(time.RFC3339),
					},
				},
			},
		}
		err := errIfGPUWaitBackoffActive(rctx)
		require.Error(t, err)
		assert.True(t, services.IsNoAvailableGPUs(err))
		after, ok := requeueAfterFromError(err)
		assert.True(t, ok)
		assert.Equal(t, 2*time.Minute, after)
	})

	t.Run("is a no-op when backoff expired", func(t *testing.T) {
		rctx := &nctx.MachineContext{
			Context: context.Background(),
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						GPUWaitRetryAfterAnnotation: fixedNow.Add(-time.Minute).Format(time.RFC3339),
					},
				},
			},
		}
		assert.NoError(t, errIfGPUWaitBackoffActive(rctx))
	})
}

func Test_createAndWaitForVM(t *testing.T) {
	ctx := context.Background()
	vmName := "test-vm"
	createdVM := vmmModels.NewVm()
	createdVM.Name = ptr.To(vmName)
	createdVM.ExtId = ptr.To("vm-uuid")

	const taskUUID = "task-uuid"

	tests := []struct {
		name string
		// taskStatus is the status returned by Tasks.Get for the create task.
		taskStatus prismModels.TaskStatus
		// taskGetErr, when set, makes Tasks.Get return an error (transient).
		taskGetErr error
		// nilTask, when true, makes Tasks.Get return a (nil, nil) response.
		nilTask bool
		// expectWait is true when the status check is expected to proceed to op.Wait.
		expectWait bool
		waitResult []*vmmModels.Vm

		wantErrSubstr    string
		wantInProgress   bool
		wantFailure      bool
		wantReturnedVM   bool
		wantNoFailureSet bool
	}{
		{
			name:           "returns the VM when task succeeded and wait yields exactly one",
			taskStatus:     prismModels.TASKSTATUS_SUCCEEDED,
			expectWait:     true,
			waitResult:     []*vmmModels.Vm{createdVM},
			wantReturnedVM: true,
		},
		{
			name:          "fails when task succeeded but wait yields no VMs",
			taskStatus:    prismModels.TASKSTATUS_SUCCEEDED,
			expectWait:    true,
			waitResult:    []*vmmModels.Vm{},
			wantErrSubstr: "expected exactly 1 VM, got 0",
			wantFailure:   true,
		},
		{
			name:          "fails when task succeeded but wait yields a nil VM",
			taskStatus:    prismModels.TASKSTATUS_SUCCEEDED,
			expectWait:    true,
			waitResult:    []*vmmModels.Vm{nil},
			wantErrSubstr: "expected exactly 1 VM, got 1",
			wantFailure:   true,
		},
		{
			name:          "fails when task succeeded but wait yields more than one VM",
			taskStatus:    prismModels.TASKSTATUS_SUCCEEDED,
			expectWait:    true,
			waitResult:    []*vmmModels.Vm{createdVM, createdVM},
			wantErrSubstr: "expected exactly 1 VM, got 2",
			wantFailure:   true,
		},
		{
			name:           "requeues (in progress) when task is still running",
			taskStatus:     prismModels.TASKSTATUS_RUNNING,
			wantInProgress: true,
		},
		{
			name:           "requeues (in progress) when task is still queued",
			taskStatus:     prismModels.TASKSTATUS_QUEUED,
			wantInProgress: true,
		},
		{
			name:           "requeues (in progress) when the task cannot be read yet",
			taskGetErr:     fmt.Errorf("transient read error"),
			wantInProgress: true,
		},
		{
			name:           "requeues (in progress) when the task has no status yet",
			nilTask:        true,
			wantInProgress: true,
		},
		{
			name:          "returns a prism task failure when the task failed, without failureReason",
			taskStatus:    prismModels.TASKSTATUS_FAILED,
			wantErrSubstr: "task task-uuid failed:",
			wantFailure:   false,
		},
		{
			name:          "returns a prism task failure when the task was canceled, without failureReason",
			taskStatus:    prismModels.TASKSTATUS_CANCELED,
			wantErrSubstr: "task task-uuid was canceled",
			wantFailure:   false,
		},
		{
			name:           "requeues (in progress) when the task is canceling",
			taskStatus:     prismModels.TASKSTATUS_CANCELING,
			wantInProgress: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockConvergedClient := NewMockConvergedClient(ctrl)
			mockCreateOp := mockconverged.NewMockOperation[vmmModels.Vm](ctrl)
			mockCreateOp.EXPECT().UUID().Return(taskUUID).AnyTimes()
			mockConvergedClient.MockVMs.EXPECT().CreateAsync(ctx, gomock.Any()).Return(mockCreateOp, nil)

			switch {
			case tt.taskGetErr != nil:
				mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(nil, tt.taskGetErr)
			case tt.nilTask:
				mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(nil, nil)
			default:
				mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
					ExtId:  ptr.To(taskUUID),
					Status: ptr.To(tt.taskStatus),
				}, nil)
			}

			if tt.expectWait {
				mockCreateOp.EXPECT().Wait(ctx).Return(tt.waitResult, nil)
			}
			// Failed/canceled branches enrich the error by listing failed subtasks.
			// CANCELING stays in progress and must not expect a subtask list.
			if tt.taskStatus == prismModels.TASKSTATUS_FAILED ||
				tt.taskStatus == prismModels.TASKSTATUS_CANCELED {
				mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil).AnyTimes()
				mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			}

			ntnxMachine := &infrav1.NutanixMachine{}
			rctx := &nctx.MachineContext{
				Context:         ctx,
				NutanixMachine:  ntnxMachine,
				ConvergedClient: mockConvergedClient.Client,
			}

			vm, err := createAndWaitForVM(ctx, rctx, vmmModels.NewVm(), vmName)

			if tt.wantInProgress {
				require.Error(t, err)
				assert.True(t, isVMCreationInProgress(err), "expected errVMCreationInProgress, got %v", err)
				assert.Nil(t, vm)
				assert.Nil(t, ntnxMachine.Status.FailureReason)
				assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
				return
			}

			if tt.wantReturnedVM {
				require.NoError(t, err)
				require.NotNil(t, vm)
				assert.Equal(t, createdVM, vm)
				assert.Nil(t, ntnxMachine.Status.FailureReason)
				assert.Empty(t, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
				return
			}

			require.Error(t, err)
			assert.False(t, isVMCreationInProgress(err))
			assert.Nil(t, vm)
			assert.ErrorContains(t, err, tt.wantErrSubstr)
			if isPrismTaskFailed(err) {
				// handleFailedVMCreate clears it once the failure is classified.
				assert.NotEmpty(t, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
			} else {
				assert.Empty(t, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
			}
			if tt.wantFailure {
				require.NotNil(t, ntnxMachine.Status.FailureReason)
				assert.Equal(t, createErrorFailureReason, *ntnxMachine.Status.FailureReason)
			} else {
				assert.Nil(t, ntnxMachine.Status.FailureReason)
				assert.True(t, isPrismTaskFailed(err), "got %v", err)
			}
		})
	}
}

func Test_pollPendingVMCreation(t *testing.T) {
	ctx := context.Background()
	const (
		taskUUID = "task-uuid"
		vmName   = "test-vm"
		vmUUID   = "vm-uuid"
	)
	createdVM := vmmModels.NewVm()
	createdVM.Name = ptr.To(vmName)
	createdVM.ExtId = ptr.To(vmUUID)

	newMachine := func() *infrav1.NutanixMachine {
		return &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      vmName,
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationTaskIDAnnotation: taskUUID,
				},
			},
		}
	}

	t.Run("running requeues without CreateAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_RUNNING),
		}, nil)

		ntnxMachine := newMachine()
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{}

		vm, err := reconciler.pollPendingVMCreation(rctx, taskUUID)
		require.Error(t, err)
		assert.True(t, isVMCreationInProgress(err))
		assert.Nil(t, vm)
		assert.Nil(t, ntnxMachine.Status.FailureReason)
		assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
	})

	t.Run("succeeded resolves a VM whose Rel is vmm:ahv:config:vm", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
			EntitiesAffected: []prismModels.EntityReference{
				{ExtId: ptr.To(vmUUID), Rel: ptr.To("vmm:ahv:config:vm")},
			},
		}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(createdVM, nil)

		stored := newMachine()
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).WithStatusSubresource(stored).Build()

		ntnxMachine := stored.DeepCopy()
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{Client: fakeClient}

		vm, err := reconciler.pollPendingVMCreation(rctx, taskUUID)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, vmUUID, ptr.Deref(vm.ExtId, ""))
		assert.Equal(t, vmUUID, ntnxMachine.Status.VmUUID)
		assert.Empty(t, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
		assert.Nil(t, ntnxMachine.Status.FailureReason)
	})

	t.Run("succeeded with no VM-typed entities falls through without failureReason", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
			EntitiesAffected: []prismModels.EntityReference{
				{ExtId: ptr.To("disk-entity"), Rel: ptr.To("vmm:ahv:disk")},
			},
		}, nil)

		ntnxMachine := newMachine()
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{}

		vm, err := reconciler.pollPendingVMCreation(rctx, taskUUID)
		require.Error(t, err)
		assert.True(t, isVMCreationTaskNotFound(err), "got %v", err)
		assert.Nil(t, vm)
		assert.Nil(t, ntnxMachine.Status.FailureReason)
		assert.Empty(t, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
	})

	t.Run("succeeded resolves one VM and clears the annotation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED),
			EntitiesAffected: []prismModels.EntityReference{
				{ExtId: ptr.To("missing-entity"), Rel: ptr.To("")},
				{ExtId: ptr.To(vmUUID), Rel: ptr.To(vmEntityRel)},
				{ExtId: ptr.To("disk-entity"), Rel: ptr.To("vmm:ahv:disk")},
			},
		}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, "missing-entity").Return(nil, converged.ErrNotFound)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(createdVM, nil)

		stored := newMachine()
		scheme := runtime.NewScheme()
		require.NoError(t, infrav1.AddToScheme(scheme))
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).WithStatusSubresource(stored).Build()

		ntnxMachine := stored.DeepCopy()
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{Client: fakeClient}

		vm, err := reconciler.pollPendingVMCreation(rctx, taskUUID)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, vmUUID, ptr.Deref(vm.ExtId, ""))
		assert.Equal(t, vmUUID, ntnxMachine.Status.VmUUID)
		assert.Equal(t, GenerateProviderID(vmUUID), ntnxMachine.Spec.ProviderID)
		assert.Empty(t, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
		assert.Nil(t, ntnxMachine.Status.FailureReason)
	})

	t.Run("failed returns prism task failure without failureReason and keeps the annotation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:  ptr.To(taskUUID),
			Status: ptr.To(prismModels.TASKSTATUS_FAILED),
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil)

		ntnxMachine := newMachine()
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{}

		vm, err := reconciler.pollPendingVMCreation(rctx, taskUUID)
		require.Error(t, err)
		assert.True(t, isPrismTaskFailed(err), "got %v", err)
		assert.False(t, isVMCreationInProgress(err))
		assert.False(t, isVMCreationTaskNotFound(err))
		assert.Nil(t, vm)
		assert.Equal(t, taskUUID, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
		assert.Nil(t, ntnxMachine.Status.FailureReason)
	})

	t.Run("not found signals the full-create fallback", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(nil, converged.ErrNotFound)

		ntnxMachine := newMachine()
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}
		reconciler := &NutanixMachineReconciler{}

		vm, err := reconciler.pollPendingVMCreation(rctx, taskUUID)
		require.Error(t, err)
		assert.True(t, isVMCreationTaskNotFound(err))
		assert.Nil(t, vm)
		assert.Nil(t, ntnxMachine.Status.FailureReason)
		assert.Empty(t, ntnxMachine.Annotations[VMCreationTaskIDAnnotation])
	})
}

func TestNutanixMachineReconciler_addCustomAttributes(t *testing.T) {
	const (
		vmName = "test-vm"
		vmUUID = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	)

	newVM := func(customAttrs []string) *vmmModels.Vm {
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(vmUUID)
		vm.CustomAttributes = customAttrs
		return vm
	}

	newMachineContext := func(ctrl *gomock.Controller) (*nctx.MachineContext, *MockConvergedClientWrapper) {
		mockConvergedClient := NewMockConvergedClient(ctrl)
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
		}
		return &nctx.MachineContext{
			Context:         context.Background(),
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}, mockConvergedClient
	}

	t.Run("should skip API call when custom attribute already present", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		rctx, _ := newMachineContext(ctrl)
		vm := newVM([]string{"providerid:" + vmUUID})

		reconciler := &NutanixMachineReconciler{}
		err := reconciler.addCustomAttributes(rctx, vm)
		assert.NoError(t, err)
	})

	t.Run("should call API when custom attribute is missing", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		rctx, mockClient := newMachineContext(ctrl)
		vm := newVM(nil)

		expectedAttr := []string{"providerid:" + vmUUID}
		updatedVM := newVM(expectedAttr)
		mockClient.MockVMs.EXPECT().
			AddVmCustomAttributes(rctx.Context, vmUUID, expectedAttr).
			Return(updatedVM, nil)

		reconciler := &NutanixMachineReconciler{}
		err := reconciler.addCustomAttributes(rctx, vm)
		assert.NoError(t, err)
	})

	t.Run("should call API when different custom attributes exist", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		rctx, mockClient := newMachineContext(ctrl)
		vm := newVM([]string{"other:attribute"})

		expectedAttr := []string{"providerid:" + vmUUID}
		updatedVM := newVM(append([]string{"other:attribute"}, expectedAttr...))
		mockClient.MockVMs.EXPECT().
			AddVmCustomAttributes(rctx.Context, vmUUID, expectedAttr).
			Return(updatedVM, nil)

		reconciler := &NutanixMachineReconciler{}
		err := reconciler.addCustomAttributes(rctx, vm)
		assert.NoError(t, err)
	})

	t.Run("should return error on non-retryable API failure and set failure status", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		rctx, mockClient := newMachineContext(ctrl)
		vm := newVM(nil)

		apiErr := &converged.APIError{Message: "not found"}
		mockClient.MockVMs.EXPECT().
			AddVmCustomAttributes(rctx.Context, vmUUID, gomock.Any()).
			Return(nil, apiErr)

		reconciler := &NutanixMachineReconciler{}
		err := reconciler.addCustomAttributes(rctx, vm)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to update custom attributes")
		assert.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.NotNil(t, rctx.NutanixMachine.Status.FailureMessage)
	})

	t.Run("should return error on retryable API failure without setting failure status", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		rctx, mockClient := newMachineContext(ctrl)
		vm := newVM(nil)

		networkErr := fmt.Errorf("connection timeout")
		mockClient.MockVMs.EXPECT().
			AddVmCustomAttributes(rctx.Context, vmUUID, gomock.Any()).
			Return(nil, networkErr)

		reconciler := &NutanixMachineReconciler{}
		err := reconciler.addCustomAttributes(rctx, vm)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to update custom attributes")
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureMessage)
	})
}

func TestNutanixMachineReconciler_getVMProfileForDeploy_ErrorHandling(t *testing.T) {
	const (
		vmName        = "test-vm"
		vmProfileUUID = "a19f0e7a-4a53-4edc-8da7-9f5a48ea8a01"
		projectExtID  = "00000000-0000-0000-0000-0000000000aa"
	)

	effectiveProject := &nctx.ProjectInfo{ExtID: ptr.To(projectExtID), Name: ptr.To("test-project")}

	newMachineContext := func(ctrl *gomock.Controller) (*nctx.MachineContext, *MockConvergedClientWrapper) {
		mockConvergedClient := NewMockConvergedClient(ctrl)
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				VMProfile: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: ptr.To(vmProfileUUID),
				},
			},
		}

		return &nctx.MachineContext{
			Context:         context.Background(),
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}, mockConvergedClient
	}

	t.Run("sets failure status when VM profile has no UUID", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		rctx, mockClient := newMachineContext(ctrl)
		// Profile is usable by the project but has no UUID set.
		profileWithoutUUID := vmmModels.NewVmProfile()
		profileWithoutUUID.ProjectExtId = ptr.To(projectExtID)
		mockClient.MockVMProfiles.EXPECT().
			Get(rctx.Context, vmProfileUUID).
			Return(profileWithoutUUID, nil)

		reconciler := &NutanixMachineReconciler{}
		_, _, err := reconciler.getVMProfileForDeploy(rctx, vmName, effectiveProject)
		require.Error(t, err)
		assert.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.NotNil(t, rctx.NutanixMachine.Status.FailureMessage)
	})

	t.Run("does not set failure status on retryable VM profile lookup error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		rctx, mockClient := newMachineContext(ctrl)
		mockClient.MockVMProfiles.EXPECT().
			Get(rctx.Context, vmProfileUUID).
			Return(nil, fmt.Errorf("connection timeout"))

		reconciler := &NutanixMachineReconciler{}
		_, _, err := reconciler.getVMProfileForDeploy(rctx, vmName, effectiveProject)
		require.Error(t, err)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureMessage)
	})
}

func TestNutanixMachineReconciler_buildDeployParamsFromProfile_CategoryErrorHandling(t *testing.T) {
	const (
		vmName      = "test-vm"
		clusterName = "test-cluster"
		peUUID      = "00056024-f4f2-a6f6-0000-00000000e7f4"
	)

	newMachineContext := func(ctrl *gomock.Controller) (*nctx.MachineContext, *MockConvergedClientWrapper) {
		mockConvergedClient := NewMockConvergedClient(ctrl)
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				BootstrapRef: &corev1.ObjectReference{
					Kind: infrav1.NutanixMachineBootstrapRefKindImage,
				},
			},
		}
		cluster := &capiv1beta2.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterName,
			},
		}
		// Pre-set ClusterCategoryCreatedCondition=True so the markCluster* helpers
		// short-circuit; the reconciler in these tests has no k8s client.
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: "default"},
			Status: infrav1.NutanixClusterStatus{
				Conditions: capiv1beta1.Conditions{
					{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue},
				},
			},
		}

		return &nctx.MachineContext{
			Context:         context.Background(),
			Cluster:         cluster,
			NutanixCluster:  ntnxCluster,
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockConvergedClient.Client,
		}, mockConvergedClient
	}

	vmProfileNoNics := &vmmModels.VmProfile{}

	t.Run("sets failure status on non-retryable category API error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		rctx, mockClient := newMachineContext(ctrl)
		mockClient.MockCategories.EXPECT().
			List(rctx.Context, gomock.Any()).
			Return(nil, &converged.APIError{Message: "not found"}).
			AnyTimes()

		testProjectExtID := "test-project-ext-id"
		reconciler := &NutanixMachineReconciler{}
		_, err := reconciler.buildDeployParamsFromProfile(rctx, vmName, peUUID, nil, vmProfileNoNics, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")})
		require.Error(t, err)
		assert.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.NotNil(t, rctx.NutanixMachine.Status.FailureMessage)
	})

	t.Run("does not set failure status on retryable category API error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		rctx, mockClient := newMachineContext(ctrl)
		mockClient.MockCategories.EXPECT().
			List(rctx.Context, gomock.Any()).
			Return(nil, fmt.Errorf("connection timeout")).
			AnyTimes()

		testProjectExtID := "test-project-ext-id"
		reconciler := &NutanixMachineReconciler{}
		_, err := reconciler.buildDeployParamsFromProfile(rctx, vmName, peUUID, nil, vmProfileNoNics, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")})
		require.Error(t, err)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureMessage)
	})
}

func nicFromJSON(t *testing.T, raw string) vmmModels.VmProfileNic {
	t.Helper()
	nic := vmmModels.NewVmProfileNic()
	require.NoError(t, json.Unmarshal([]byte(raw), nic))
	return *nic
}

func TestProfileNicTakesSubnet_fromDecodedJSON(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantTakes  bool
		wantVeth   bool
		wantDp     bool
		wantErrMsg string
	}{
		{
			name: "virtual Ethernet with omitted model",
			raw: `{
				"extId": "nic-1",
				"$backingInfoItemDiscriminator": "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo",
				"backingInfo": {"$objectType": "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo"}
			}`,
			wantTakes: true,
			wantVeth:  true,
		},
		{
			name: "virtual Ethernet E1000",
			raw: `{
				"extId": "nic-1",
				"$backingInfoItemDiscriminator": "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo",
				"backingInfo": {
					"$objectType": "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo",
					"model": "E1000"
				}
			}`,
			wantTakes: true,
			wantVeth:  true,
		},
		{
			name: "DP-offload",
			raw: `{
				"extId": "dp-1",
				"$backingInfoItemDiscriminator": "vmm.v4.ahv.config.VmProfileDpOffloadNicBackingInfo",
				"backingInfo": {
					"$objectType": "vmm.v4.ahv.config.VmProfileDpOffloadNicBackingInfo",
					"nicProfileReference": {"extId": "np-1"}
				}
			}`,
			wantTakes: true,
			wantDp:    true,
		},
		{
			name: "virtual Ethernet with only backingInfo $objectType",
			raw: `{
				"extId": "nic-1",
				"backingInfo": {"$objectType": "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo"}
			}`,
			wantTakes: true,
			wantVeth:  true,
		},
		{
			name: "DP-offload with only backingInfo $objectType",
			raw: `{
				"extId": "dp-1",
				"backingInfo": {
					"$objectType": "vmm.v4.ahv.config.VmProfileDpOffloadNicBackingInfo",
					"nicProfileReference": {"extId": "np-1"}
				}
			}`,
			wantTakes: true,
			wantDp:    true,
		},
		{
			name:       "unsupported backing type",
			raw:        `{"extId": "nic-1", "backingInfo": {"$objectType": "vmm.v4.ahv.config.VmProfileSriovNicBackingInfo"}}`,
			wantErrMsg: "vmProfile NIC nic-1 has unsupported backing type vmm.v4.ahv.config.VmProfileSriovNicBackingInfo",
		},
		{
			name:       "missing backingInfo",
			raw:        `{"extId": "nic-1"}`,
			wantErrMsg: "vmProfile NIC nic-1 has no backing type",
		},
		{
			// The SDK decodes an untyped backing as its only typed variant.
			name:      "backingInfo without a type decodes as DP-offload",
			raw:       `{"extId": "nic-1", "backingInfo": {}}`,
			wantTakes: true,
			wantDp:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nic := nicFromJSON(t, tt.raw)
			assert.Equal(t, tt.wantDp, profileNicIsDpOffload(nic))
			assert.Equal(t, tt.wantVeth, profileNicIsVirtualEthernet(nic))
			assert.Equal(t, tt.wantTakes, profileNicTakesSubnet(nic))
			err := validateProfileNicBacking(nic)
			if tt.wantErrMsg == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErrMsg)
			assert.False(t, isRetryableAPIError(err))
		})
	}
}

func TestDpOffloadNoSubnetMessage(t *testing.T) {
	msg := dpOffloadNoSubnetMessage("dp-1", []string{"pc", "redacted", "missing"}, map[string]services.SubnetDpOffloadInfo{
		"pc":       {Name: "prism-central-network", Type: "VLAN, basic"},
		"redacted": {Name: "hidden", Type: "unknown type $REDACTED"},
	})
	assert.Equal(t,
		"DP Offload NIC dp-1 requires an Overlay or Advanced VLAN subnet; none of the machine subnets are Overlay or Advanced VLAN: "+
			"prism-central-network (VLAN, basic), hidden (unknown type $REDACTED), missing (unknown type)",
		msg)
}

func TestNutanixMachineReconciler_buildDeployNicsFromProfile(t *testing.T) {
	virtualEthernetNic := func(extID, model string) vmmModels.VmProfileNic {
		modelJSON := ""
		if model != "" {
			modelJSON = fmt.Sprintf(`,"model":%q`, model)
		}
		return nicFromJSON(t, fmt.Sprintf(`{
			"extId": %q,
			"$backingInfoItemDiscriminator": "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo",
			"backingInfo": {
				"$objectType": "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo"%s
			}
		}`, extID, modelJSON))
	}
	regularNic := func(extID string) vmmModels.VmProfileNic {
		// Model omitted on a virtual-Ethernet backing (documented VIRTIO default).
		return virtualEthernetNic(extID, "")
	}
	dpOffloadNic := func(extID string) vmmModels.VmProfileNic {
		nic := vmmModels.NewVmProfileNic()
		nic.ExtId = ptr.To(extID)
		backing := vmmModels.NewVmProfileDpOffloadNicBackingInfo()
		backing.NicProfileReference = vmmModels.NewNicProfileReference()
		require.NoError(t, nic.SetBackingInfo(*backing))
		return *nic
	}
	unknownBackingNic := func(extID string) vmmModels.VmProfileNic {
		return nicFromJSON(t, fmt.Sprintf(`{
			"extId": %q,
			"backingInfo": {"$objectType": "vmm.v4.ahv.config.VmProfileSomethingNewBackingInfo"}
		}`, extID))
	}
	emptyBackingNic := func(extID string) vmmModels.VmProfileNic {
		return nicFromJSON(t, fmt.Sprintf(`{"extId": %q}`, extID))
	}
	profileWith := func(nics ...vmmModels.VmProfileNic) *vmmModels.VmProfile {
		profile := vmmModels.NewVmProfile()
		profile.VmConfiguration = vmmModels.NewVmProfileVmConfiguration()
		profile.VmConfiguration.Nics = nics
		return profile
	}
	newMachineContext := func() *nctx.MachineContext {
		return &nctx.MachineContext{
			Context:        context.Background(),
			NutanixMachine: &infrav1.NutanixMachine{},
		}
	}

	type deployNic struct {
		profileNicExtID string
		subnetUUID      string
	}
	toDeployNics := func(nics []vmmModels.VmProfileDeployVmNic) []deployNic {
		out := make([]deployNic, len(nics))
		for i, nic := range nics {
			out[i].profileNicExtID = ptr.Deref(nic.VmProfileNicExtId, "")
			if nic.Subnet != nil {
				out[i].subnetUUID = ptr.Deref(nic.Subnet.ExtId, "")
			}
		}
		return out
	}

	overlay := subnetModels.SUBNETTYPE_OVERLAY
	vlan := subnetModels.SUBNETTYPE_VLAN
	overlaySubnet := func(id, name string) *subnetModels.Subnet {
		return &subnetModels.Subnet{ExtId: ptr.To(id), Name: ptr.To(name), SubnetType: &overlay}
	}
	vlanSubnet := func(id, name string, advanced bool) *subnetModels.Subnet {
		return &subnetModels.Subnet{ExtId: ptr.To(id), Name: ptr.To(name), SubnetType: &vlan, IsAdvancedNetworking: ptr.To(advanced)}
	}
	contextWithSubnets := func(ctrl *gomock.Controller, subnets ...*subnetModels.Subnet) *nctx.MachineContext {
		mockClient := NewMockConvergedClient(ctrl)
		for _, s := range subnets {
			mockClient.MockSubnets.EXPECT().Get(gomock.Any(), *s.ExtId).Return(s, nil)
		}
		rctx := newMachineContext()
		rctx.ConvergedClient = mockClient.Client
		return rctx
	}
	machineContextForProfile := func(t *testing.T, profile *vmmModels.VmProfile, subnetUUIDs []string, wantErr string) *nctx.MachineContext {
		t.Helper()
		if wantErr != "" || len(subnetUUIDs) == 0 || profile.VmConfiguration == nil ||
			!slices.ContainsFunc(profile.VmConfiguration.Nics, profileNicIsDpOffload) {
			return newMachineContext()
		}
		ctrl := gomock.NewController(t)
		subnets := make([]*subnetModels.Subnet, 0, len(subnetUUIDs))
		seen := map[string]bool{}
		for _, id := range subnetUUIDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			subnets = append(subnets, overlaySubnet(id, id))
		}
		return contextWithSubnets(ctrl, subnets...)
	}

	tests := []struct {
		name        string
		profile     *vmmModels.VmProfile
		subnetUUIDs []string
		want        []deployNic
		wantErr     string
	}{
		{
			name:        "profile without NICs deploys no NICs",
			profile:     &vmmModels.VmProfile{},
			subnetUUIDs: []string{"subnet-1"},
			want:        nil,
		},
		{
			name:        "maps each subnet to the regular NIC at the same index",
			profile:     profileWith(regularNic("nic-1"), regularNic("nic-2")),
			subnetUUIDs: []string{"subnet-1", "subnet-2"},
			want:        []deployNic{{"nic-1", "subnet-1"}, {"nic-2", "subnet-2"}},
		},
		{
			name:        "leaves extra regular NICs out when there are fewer subnets",
			profile:     profileWith(regularNic("nic-1"), regularNic("nic-2")),
			subnetUUIDs: []string{"subnet-1"},
			want:        []deployNic{{"nic-1", "subnet-1"}},
		},
		{
			name:        "one virtual-Ethernet plus one DP-offload with a single subnet maps both",
			profile:     profileWith(regularNic("nic-1"), dpOffloadNic("dp-1")),
			subnetUUIDs: []string{"subnet-1"},
			want:        []deployNic{{"nic-1", "subnet-1"}, {"dp-1", "subnet-1"}},
		},
		{
			name:        "gives the first subnet to a leading DP-offload NIC when only one is listed",
			profile:     profileWith(dpOffloadNic("dp-1"), regularNic("nic-1")),
			subnetUUIDs: []string{"subnet-1"},
			want:        []deployNic{{"dp-1", "subnet-1"}, {"nic-1", "subnet-1"}},
		},
		{
			name:        "gives the second subnet to the DP-offload NIC when two are listed",
			profile:     profileWith(regularNic("nic-1"), dpOffloadNic("dp-1")),
			subnetUUIDs: []string{"subnet-1", "subnet-2"},
			want:        []deployNic{{"nic-1", "subnet-1"}, {"dp-1", "subnet-2"}},
		},
		{
			name:        "regular NIC keeps the first subnet even when DP-offload NIC comes first",
			profile:     profileWith(dpOffloadNic("dp-1"), regularNic("nic-1")),
			subnetUUIDs: []string{"subnet-1", "subnet-2"},
			want:        []deployNic{{"dp-1", "subnet-2"}, {"nic-1", "subnet-1"}},
		},
		{
			name:        "DP-offload-only profile maps subnets in order",
			profile:     profileWith(dpOffloadNic("dp-1"), dpOffloadNic("dp-2")),
			subnetUUIDs: []string{"subnet-1", "subnet-2"},
			want:        []deployNic{{"dp-1", "subnet-1"}, {"dp-2", "subnet-2"}},
		},
		{
			name:        "mix profile extra DP-offload NICs reuse the first subnet instead of empty",
			profile:     profileWith(regularNic("nic-1"), dpOffloadNic("dp-1"), dpOffloadNic("dp-2"), dpOffloadNic("dp-3")),
			subnetUUIDs: []string{"subnet-1"},
			want: []deployNic{
				{"nic-1", "subnet-1"},
				{"dp-1", "subnet-1"},
				{"dp-2", "subnet-1"},
				{"dp-3", "subnet-1"},
			},
		},
		{
			name:        "fails when there are more subnets than profile NICs",
			profile:     profileWith(regularNic("nic-1"), dpOffloadNic("dp-1")),
			subnetUUIDs: []string{"subnet-1", "subnet-2", "subnet-3"},
			wantErr:     "vmProfile has 2 NICs but 3 subnets provided",
		},
		{
			name:        "E1000 virtual-Ethernet NIC takes a subnet",
			profile:     profileWith(virtualEthernetNic("nic-1", "E1000")),
			subnetUUIDs: []string{"subnet-1"},
			want:        []deployNic{{"nic-1", "subnet-1"}},
		},
		{
			name:        "fails terminally when a NIC has no backing",
			profile:     profileWith(emptyBackingNic("nic-1"), regularNic("nic-2")),
			subnetUUIDs: []string{"subnet-1"},
			wantErr:     "vmProfile NIC nic-1 has no backing type",
		},
		{
			name:        "fails terminally when a NIC has an unknown backing type",
			profile:     profileWith(regularNic("nic-1"), unknownBackingNic("nic-2")),
			subnetUUIDs: []string{"subnet-1"},
			wantErr:     "vmProfile NIC nic-2 has unsupported backing type vmm.v4.ahv.config.VmProfileSomethingNewBackingInfo",
		},
		{
			name:        "fails when a DP-offload NIC has no extId",
			profile:     profileWith(regularNic("nic-1"), dpOffloadNic("")),
			subnetUUIDs: []string{"subnet-1"},
			wantErr:     "vmProfile NIC extId missing for nic index 1",
		},
		{
			name:        "fails when a regular NIC has no extId",
			profile:     profileWith(regularNic("nic-1"), regularNic("")),
			subnetUUIDs: []string{"subnet-1"},
			wantErr:     "vmProfile NIC extId missing for nic index 1",
		},
		{
			name:        "fails when a DP-offload NIC exists and no subnets are listed",
			profile:     profileWith(regularNic("nic-1"), dpOffloadNic("dp-1")),
			subnetUUIDs: nil,
			wantErr:     "DP Offload NIC dp-1 requires a subnet",
		},
	}

	t.Run("detects a DP-offload NIC in a VM profile decoded from the API", func(t *testing.T) {
		profileJSON := `{
			"extId": "profile-1",
			"vmConfiguration": {
				"nics": [
					{
						"extId": "nic-1",
						"$backingInfoItemDiscriminator": "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo",
						"backingInfo": {
							"$objectType": "vmm.v4.ahv.config.VmProfileVirtualEthernetNicBackingInfo"
						}
					},
					{
						"extId": "dp-1",
						"$backingInfoItemDiscriminator": "vmm.v4.ahv.config.VmProfileDpOffloadNicBackingInfo",
						"backingInfo": {
							"$objectType": "vmm.v4.ahv.config.VmProfileDpOffloadNicBackingInfo",
							"nicProfileReference": {"extId": "np-bf3-offload"}
						}
					}
				]
			}
		}`
		profile := vmmModels.NewVmProfile()
		require.NoError(t, json.Unmarshal([]byte(profileJSON), profile))

		ctrl := gomock.NewController(t)
		rctx := contextWithSubnets(ctrl, overlaySubnet("subnet-1", "subnet-1"))
		nics, err := (&NutanixMachineReconciler{}).buildDeployNicsFromProfile(rctx, "test-vm", []string{"subnet-1"}, profile, nil)
		require.NoError(t, err)
		assert.Equal(t, []deployNic{{"nic-1", "subnet-1"}, {"dp-1", "subnet-1"}}, toDeployNics(nics))
	})

	t.Run("skips a basic VLAN for the DP-offload NIC and reuses the overlay", func(t *testing.T) {
		// vv: profile [virtio, dp-offload] with spec.subnet [uvm_network, prism-central-network].
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		rctx := contextWithSubnets(ctrl,
			overlaySubnet("uvm", "uvm_network"),
			vlanSubnet("pc", "prism-central-network", false),
		)

		nics, err := (&NutanixMachineReconciler{}).buildDeployNicsFromProfile(
			rctx, "test-vm", []string{"uvm", "pc"}, profileWith(regularNic("nic-1"), dpOffloadNic("dp-1")), nil)
		require.NoError(t, err)
		assert.Equal(t, []deployNic{{"nic-1", "uvm"}, {"dp-1", "uvm"}}, toDeployNics(nics))
	})

	t.Run("gives a basic VLAN to a regular NIC and the overlay to the DP-offload NIC", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		rctx := contextWithSubnets(ctrl,
			vlanSubnet("pc", "prism-central-network", false),
			overlaySubnet("uvm", "uvm_network"),
		)

		nics, err := (&NutanixMachineReconciler{}).buildDeployNicsFromProfile(
			rctx, "test-vm", []string{"pc", "uvm"}, profileWith(regularNic("nic-1"), dpOffloadNic("dp-1")), nil)
		require.NoError(t, err)
		assert.Equal(t, []deployNic{{"nic-1", "pc"}, {"dp-1", "uvm"}}, toDeployNics(nics))
	})

	t.Run("accepts an advanced VLAN on a DP-offload NIC", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		rctx := contextWithSubnets(ctrl,
			overlaySubnet("uvm", "uvm_network"),
			vlanSubnet("adv", "advanced-vlan", true),
		)

		nics, err := (&NutanixMachineReconciler{}).buildDeployNicsFromProfile(
			rctx, "test-vm", []string{"uvm", "adv"}, profileWith(regularNic("nic-1"), dpOffloadNic("dp-1")), nil)
		require.NoError(t, err)
		assert.Equal(t, []deployNic{{"nic-1", "uvm"}, {"dp-1", "adv"}}, toDeployNics(nics))
	})

	t.Run("fails terminally when only basic VLANs are available for a DP-offload NIC", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		rctx := contextWithSubnets(ctrl, vlanSubnet("pc", "prism-central-network", false))

		_, err := (&NutanixMachineReconciler{}).buildDeployNicsFromProfile(
			rctx, "test-vm", []string{"pc"}, profileWith(regularNic("nic-1"), dpOffloadNic("dp-1")), nil)
		require.ErrorContains(t, err, "requires an Overlay or Advanced VLAN subnet")
		require.ErrorContains(t, err, "prism-central-network (VLAN, basic)")
		assert.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.False(t, isRetryableAPIError(err))
	})

	t.Run("does not look up subnets when the profile has no DP-offload NIC", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		rctx := contextWithSubnets(ctrl)

		nics, err := (&NutanixMachineReconciler{}).buildDeployNicsFromProfile(
			rctx, "test-vm", []string{"subnet-1"}, profileWith(regularNic("nic-1")), nil)
		require.NoError(t, err)
		assert.Equal(t, []deployNic{{"nic-1", "subnet-1"}}, toDeployNics(nics))
	})

	t.Run("DP-only profile skips a leading basic VLAN and reuses the overlay", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		rctx := contextWithSubnets(ctrl,
			vlanSubnet("pc", "prism-central-network", false),
			overlaySubnet("uvm", "uvm_network"),
		)

		nics, err := (&NutanixMachineReconciler{}).buildDeployNicsFromProfile(
			rctx, "test-vm", []string{"pc", "uvm"}, profileWith(dpOffloadNic("dp-1"), dpOffloadNic("dp-2")), nil)
		require.NoError(t, err)
		assert.Equal(t, []deployNic{{"dp-1", "uvm"}, {"dp-2", "uvm"}}, toDeployNics(nics))
	})

	t.Run("does not set failure status when subnet lookup is retryable", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockSubnets.EXPECT().Get(gomock.Any(), "subnet-1").
			Return(nil, &converged.APIError{Kind: converged.ErrInternal, Message: "pc internal error"})
		rctx := newMachineContext()
		rctx.ConvergedClient = mockClient.Client

		_, err := (&NutanixMachineReconciler{}).buildDeployNicsFromProfile(
			rctx, "test-vm", []string{"subnet-1"}, profileWith(dpOffloadNic("dp-1")), nil)
		require.ErrorContains(t, err, "failed to resolve DP-offload subnets for VM test-vm")
		assert.True(t, isRetryableAPIError(err))
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
	})

	t.Run("sets terminal failure when subnet lookup is not found", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockSubnets.EXPECT().Get(gomock.Any(), "subnet-1").
			Return(nil, &converged.APIError{Kind: converged.ErrNotFound, Message: "subnet not found"})
		rctx := newMachineContext()
		rctx.ConvergedClient = mockClient.Client

		_, err := (&NutanixMachineReconciler{}).buildDeployNicsFromProfile(
			rctx, "test-vm", []string{"subnet-1"}, profileWith(dpOffloadNic("dp-1")), nil)
		require.ErrorContains(t, err, "failed to resolve DP-offload subnets for VM test-vm")
		assert.False(t, isRetryableAPIError(err))
		assert.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rctx := machineContextForProfile(t, tt.profile, tt.subnetUUIDs, tt.wantErr)
			reconciler := &NutanixMachineReconciler{}

			nics, err := reconciler.buildDeployNicsFromProfile(rctx, "test-vm", tt.subnetUUIDs, tt.profile, nil)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
				return
			}
			require.NoError(t, err)
			if tt.want == nil {
				assert.Empty(t, nics)
				return
			}
			assert.Equal(t, tt.want, toDeployNics(nics))
		})
	}
}

func TestNutanixMachineReconciler_assignAddressesToMachine(t *testing.T) {
	newIPv4Address := func(ip string) *vmmCommonConfig.IPv4Address {
		addr := vmmCommonConfig.NewIPv4Address()
		addr.Value = ptr.To(ip)
		return addr
	}

	newNicWithDeprecatedNetworkInfo := func(ip string) *vmmModels.Nic {
		nic := vmmModels.NewNic()
		nic.NetworkInfo = vmmModels.NewNicNetworkInfo()
		nic.NetworkInfo.Ipv4Config = vmmModels.NewIpv4Config()
		nic.NetworkInfo.Ipv4Config.IpAddress = newIPv4Address(ip)
		return nic
	}

	newNicWithVirtualEthernetInfo := func(ip string) *vmmModels.Nic {
		nic := vmmModels.NewNic()
		info := vmmModels.NewVirtualEthernetNicNetworkInfo()
		info.Ipv4Config = vmmModels.NewIpv4Config()
		info.Ipv4Config.IpAddress = newIPv4Address(ip)
		require.NoError(t, nic.SetNicNetworkInfo(*info))
		return nic
	}

	newNicWithDpOffloadInfo := func(ip string) *vmmModels.Nic {
		nic := vmmModels.NewNic()
		info := vmmModels.NewDpOffloadNicNetworkInfo()
		info.Ipv4Config = vmmModels.NewIpv4Config()
		info.Ipv4Config.IpAddress = newIPv4Address(ip)
		require.NoError(t, nic.SetNicNetworkInfo(*info))
		return nic
	}

	newNicWithSriovInfo := func() *vmmModels.Nic {
		nic := vmmModels.NewNic()
		info := vmmModels.NewSriovNicNetworkInfo()
		info.VlanId = ptr.To(100)
		require.NoError(t, nic.SetNicNetworkInfo(*info))
		return nic
	}

	newNicWithLearnedIPs := func(ips ...string) *vmmModels.Nic {
		nic := vmmModels.NewNic()
		info := vmmModels.NewVirtualEthernetNicNetworkInfo()
		info.Ipv4Info = vmmModels.NewIpv4Info()
		for _, ip := range ips {
			info.Ipv4Info.LearnedIpAddresses = append(info.Ipv4Info.LearnedIpAddresses, *newIPv4Address(ip))
		}
		require.NoError(t, nic.SetNicNetworkInfo(*info))
		return nic
	}

	buildVM := func(nics ...*vmmModels.Nic) *vmmModels.Vm {
		vm := vmmModels.NewVm()
		vm.Name = ptr.To("vm-name")
		for _, nic := range nics {
			vm.Nics = append(vm.Nics, *nic)
		}
		return vm
	}

	t.Run("deprecated NetworkInfo with static IP", func(t *testing.T) {
		rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}
		reconciler := &NutanixMachineReconciler{}
		err := reconciler.assignAddressesToMachine(rctx, buildVM(newNicWithDeprecatedNetworkInfo("10.10.10.10")))

		require.NoError(t, err)
		require.Len(t, rctx.NutanixMachine.Status.Addresses, 3)
		assert.Equal(t, "10.10.10.10", rctx.NutanixMachine.Status.Addresses[0].Address)
		assert.Equal(t, "vm-name", rctx.NutanixMachine.Status.Addresses[1].Address)
		assert.Equal(t, "vm-name", rctx.NutanixMachine.Status.Addresses[2].Address)
	})

	t.Run("new NicNetworkInfo with static IP", func(t *testing.T) {
		rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}
		reconciler := &NutanixMachineReconciler{}
		err := reconciler.assignAddressesToMachine(rctx, buildVM(newNicWithVirtualEthernetInfo("10.10.10.12")))

		require.NoError(t, err)
		require.Len(t, rctx.NutanixMachine.Status.Addresses, 3)
		assert.Equal(t, "10.10.10.12", rctx.NutanixMachine.Status.Addresses[0].Address, rctx.NutanixMachine.Status.Addresses[1].Address)
	})

	t.Run("new NicNetworkInfo with learned IPs", func(t *testing.T) {
		rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}
		reconciler := &NutanixMachineReconciler{}
		err := reconciler.assignAddressesToMachine(rctx, buildVM(newNicWithLearnedIPs("10.10.10.13")))

		require.NoError(t, err)
		require.Len(t, rctx.NutanixMachine.Status.Addresses, 3)
		assert.Equal(t, "10.10.10.13", rctx.NutanixMachine.Status.Addresses[0].Address)
	})

	t.Run("DpOffloadNicNetworkInfo with static IP", func(t *testing.T) {
		rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}
		reconciler := &NutanixMachineReconciler{}
		err := reconciler.assignAddressesToMachine(rctx, buildVM(newNicWithDpOffloadInfo("10.10.10.20")))

		require.NoError(t, err)
		require.Len(t, rctx.NutanixMachine.Status.Addresses, 3)
		assert.Equal(t, "10.10.10.20", rctx.NutanixMachine.Status.Addresses[0].Address)
	})

	t.Run("SriovNicNetworkInfo falls back to deprecated NetworkInfo", func(t *testing.T) {
		nic := newNicWithSriovInfo()
		nic.NetworkInfo = vmmModels.NewNicNetworkInfo()
		nic.NetworkInfo.Ipv4Config = vmmModels.NewIpv4Config()
		nic.NetworkInfo.Ipv4Config.IpAddress = newIPv4Address("10.10.10.30")

		rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}
		reconciler := &NutanixMachineReconciler{}
		err := reconciler.assignAddressesToMachine(rctx, buildVM(nic))

		require.NoError(t, err)
		require.Len(t, rctx.NutanixMachine.Status.Addresses, 3)
		assert.Equal(t, "10.10.10.30", rctx.NutanixMachine.Status.Addresses[0].Address)
	})

	t.Run("SriovNicNetworkInfo without deprecated NetworkInfo yields no addresses", func(t *testing.T) {
		rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}
		reconciler := &NutanixMachineReconciler{}
		err := reconciler.assignAddressesToMachine(rctx, buildVM(
			newNicWithVirtualEthernetInfo("10.10.10.10"),
			newNicWithSriovInfo(),
		))

		require.NoError(t, err)
		require.Len(t, rctx.NutanixMachine.Status.Addresses, 3)
		assert.Equal(t, "10.10.10.10", rctx.NutanixMachine.Status.Addresses[0].Address)
		assert.Equal(t, "vm-name", rctx.NutanixMachine.Status.Addresses[1].Address)
		assert.Equal(t, "vm-name", rctx.NutanixMachine.Status.Addresses[2].Address)
	})

	t.Run("prefers new NicNetworkInfo over deprecated NetworkInfo", func(t *testing.T) {
		rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}

		nic := newNicWithVirtualEthernetInfo("10.10.10.50")
		nic.NetworkInfo = vmmModels.NewNicNetworkInfo()
		nic.NetworkInfo.Ipv4Config = vmmModels.NewIpv4Config()
		nic.NetworkInfo.Ipv4Config.IpAddress = newIPv4Address("10.10.10.99")

		reconciler := &NutanixMachineReconciler{}
		err := reconciler.assignAddressesToMachine(rctx, buildVM(nic))

		require.NoError(t, err)
		require.Len(t, rctx.NutanixMachine.Status.Addresses, 3)
		assert.Equal(t, "10.10.10.50", rctx.NutanixMachine.Status.Addresses[0].Address)
	})

	t.Run("multiple NICs with mixed sources", func(t *testing.T) {
		rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}
		reconciler := &NutanixMachineReconciler{}
		err := reconciler.assignAddressesToMachine(rctx, buildVM(
			newNicWithDeprecatedNetworkInfo("10.10.10.10"),
			newNicWithVirtualEthernetInfo("10.10.10.11"),
		))

		require.NoError(t, err)
		require.Len(t, rctx.NutanixMachine.Status.Addresses, 4)
	})

	t.Run("fails if no IP addresses found", func(t *testing.T) {
		rctx := &nctx.MachineContext{}
		reconciler := &NutanixMachineReconciler{}
		err := reconciler.assignAddressesToMachine(rctx, buildVM())

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "unable to determine network interfaces")
	})
}

func TestNutanixMachineReconciler_VMUUIDPrioritization(t *testing.T) {
	t.Run("should prioritize Machine.Status.NodeInfo.SystemUUID over VmUUID during VM deletion", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		systemUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		vmUUID := "different-uuid-1111-2222-3333-444444444444"

		// Create NutanixMachine with VmUUID in Status
		projectUUID := "test-project-uuid"
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1.NutanixMachineSpec{
				Project: &infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID,
					UUID: &projectUUID,
				},
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		// Add finalizers to test removal
		ntnxMachine.Finalizers = []string{
			infrav1.NutanixMachineFinalizer,
		}

		// Create Machine with SystemUUID in NodeInfo
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: &corev1.NodeSystemInfo{
					SystemUUID: systemUUID,
				},
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		mockConvergedClient := NewMockConvergedClient(ctrl)

		// Create mock VM matching the systemUUID (not VmUUID)
		vm := vmmModels.NewVm()
		vm.Name = ptr.To(vmName)
		vm.ExtId = ptr.To(systemUUID)
		vm.Project = vmmModels.NewProjectReference()
		vm.Project.ExtId = &projectUUID

		// Should get VM by systemUUID, NOT VmUUID
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, systemUUID).Return(vm, nil)
		mockConvergedClient.MockTasks.EXPECT().List(ctx, gomock.Any()).Return([]prismModels.Task{}, nil)

		mockOperation := mockconverged.NewMockOperation[converged.NoEntity](ctrl)
		mockConvergedClient.MockVMs.EXPECT().DeleteAsync(ctx, systemUUID).Return(mockOperation, nil)
		mockOperation.EXPECT().UUID().Return("task-uuid-123").AnyTimes()
		expectDeleteTaskRunning(mockConvergedClient, "task-uuid-123")

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler
		reconciler := &NutanixMachineReconciler{}

		// Test reconcileDelete - should use systemUUID, not VmUUID
		result, err := reconciler.reconcileDelete(rctx)

		// Verify results
		assert.NoError(t, err)
		assert.Equal(t, reconcile.Result{RequeueAfter: 5 * time.Second}, result)
		assert.Equal(t, "task-uuid-123", ntnxMachine.Annotations[VMDeletionTaskIDAnnotation])
	})

	t.Run("should prioritize Machine.Status.NodeInfo.SystemUUID when finding VM", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		systemUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		vmUUID := "different-uuid-1111-2222-3333-444444444444"

		// Create NutanixMachine with VmUUID in Status
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		// Create Machine with SystemUUID in NodeInfo
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: &corev1.NodeSystemInfo{
					SystemUUID: systemUUID,
				},
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock clients
		mockConvergedClient := NewMockConvergedClient(ctrl)
		testProjectExtID := "test-project-ext-id"

		// Mock FindVM to return VM matching systemUUID (already powered on)
		expectedVm := vmmModels.NewVm()
		expectedVm.Name = ptr.To(vmName)
		expectedVm.ExtId = ptr.To(systemUUID)
		expectedVm.PowerState = vmmModels.POWERSTATE_ON.Ref()
		expectedVm.Project = vmmModels.NewProjectReference()
		expectedVm.Project.ExtId = &testProjectExtID
		// Should get VM by systemUUID, NOT VmUUID
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, systemUUID).Return(expectedVm, nil)

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler with a fake client so the adoption path can persist identity.
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}

		// Test getOrCreateVM - should use systemUUID, not VmUUID
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)

		// Verify results
		assert.NoError(t, err)
		assert.NotNil(t, vm)
		assert.Equal(t, vmName, *vm.Name)
		assert.Equal(t, systemUUID, *vm.ExtId)
	})

	t.Run("should fall back to VmUUID when Machine.Status.NodeInfo is nil", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		// Create NutanixMachine with VmUUID in Status
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		// Create Machine WITHOUT NodeInfo (fallback scenario)
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: nil,
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock clients
		mockConvergedClient := NewMockConvergedClient(ctrl)
		testProjectExtID := "test-project-ext-id"

		// Mock FindVM to return VM matching VmUUID (already powered on)
		expectedVm := vmmModels.NewVm()
		expectedVm.Name = ptr.To(vmName)
		expectedVm.ExtId = ptr.To(vmUUID)
		expectedVm.PowerState = vmmModels.POWERSTATE_ON.Ref()
		expectedVm.Project = vmmModels.NewProjectReference()
		expectedVm.Project.ExtId = &testProjectExtID
		// Should get VM by VmUUID since NodeInfo is nil
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(expectedVm, nil)

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler with a fake client so the adoption path can persist identity.
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}

		// Test getOrCreateVM - should use VmUUID
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)

		// Verify results
		assert.NoError(t, err)
		assert.NotNil(t, vm)
		assert.Equal(t, vmName, *vm.Name)
		assert.Equal(t, vmUUID, *vm.ExtId)
	})

	t.Run("should fall back to VmUUID when Machine.Status.NodeInfo.SystemUUID is empty", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		ctx := context.Background()
		vmName := "test-vm"
		vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		// Create NutanixMachine with VmUUID in Status
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: vmUUID,
			},
		}

		// Create Machine with empty SystemUUID (fallback scenario)
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName,
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: &corev1.NodeSystemInfo{
					SystemUUID: "", // Empty
				},
			},
		}

		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
		}

		// Create mock clients
		mockConvergedClient := NewMockConvergedClient(ctrl)
		testProjectExtID := "test-project-ext-id"

		// Mock FindVM to return VM matching VmUUID (already powered on)
		expectedVm := vmmModels.NewVm()
		expectedVm.Name = ptr.To(vmName)
		expectedVm.ExtId = ptr.To(vmUUID)
		expectedVm.PowerState = vmmModels.POWERSTATE_ON.Ref()
		expectedVm.Project = vmmModels.NewProjectReference()
		expectedVm.Project.ExtId = &testProjectExtID
		// Should get VM by VmUUID since SystemUUID is empty
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(expectedVm, nil)

		// Create machine context
		rctx := &nctx.MachineContext{
			Context:         ctx,
			Machine:         machine,
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  ntnxCluster,
			ConvergedClient: mockConvergedClient.Client,
		}

		// Create reconciler with a fake client so the adoption path can persist identity.
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, ntnxMachine)}

		// Test getOrCreateVM - should use VmUUID
		vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)

		// Verify results
		assert.NoError(t, err)
		assert.NotNil(t, vm)
		assert.Equal(t, vmName, *vm.Name)
		assert.Equal(t, vmUUID, *vm.ExtId)
	})
}

func TestNutanixMachineReconciler_syncVmUUID(t *testing.T) {
	validUUID1 := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	validUUID2 := "a1b2c3d4-e5f6-4321-9876-543210fedcba"
	invalidUUID := "not-a-valid-uuid"

	t.Run("should sync VmUUID when SystemUUID is different and patchMachine succeeds", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// Machine with SystemUUID
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: &corev1.NodeSystemInfo{
					SystemUUID: validUUID1,
				},
			},
		}

		// NutanixMachine with different VmUUID
		nutanixMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: validUUID2,
			},
		}

		// Create a fake client
		scheme := runtime.NewScheme()
		_ = infrav1.AddToScheme(scheme)
		_ = capiv1beta2.AddToScheme(scheme)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nutanixMachine).WithStatusSubresource(nutanixMachine).Build()

		rctx := &nctx.MachineContext{
			Context:        ctx,
			Machine:        machine,
			NutanixMachine: nutanixMachine,
		}

		reconciler := &NutanixMachineReconciler{
			Client: fakeClient,
		}

		// Call syncVmUUID with vmExtId
		err := reconciler.syncVmUUID(rctx, validUUID2)

		// Verify results
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(nutanixMachine.Status.VmUUID).To(Equal(validUUID1), "VmUUID should be synced to SystemUUID (prioritized over vmExtId)")

		// Mutating the in-memory object proves nothing about durability - patchMachine could
		// compute an empty diff and skip the API call entirely while the local pointer still
		// shows the new value. Re-fetch independently from the fake client's store to confirm
		// the patch actually reached the server.
		persisted := &infrav1.NutanixMachine{}
		g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(nutanixMachine), persisted)).To(Succeed())
		g.Expect(persisted.Status.VmUUID).To(Equal(validUUID1), "VmUUID update must be durably persisted, not just mutated in memory")
	})

	t.Run("should not update VmUUID when SystemUUID matches", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// Machine with SystemUUID
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: &corev1.NodeSystemInfo{
					SystemUUID: validUUID1,
				},
			},
		}

		// NutanixMachine with same VmUUID
		nutanixMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: validUUID1,
			},
		}

		// Create a fake client
		scheme := runtime.NewScheme()
		_ = infrav1.AddToScheme(scheme)
		_ = capiv1beta2.AddToScheme(scheme)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nutanixMachine).WithStatusSubresource(nutanixMachine).Build()

		rctx := &nctx.MachineContext{
			Context:        ctx,
			Machine:        machine,
			NutanixMachine: nutanixMachine,
		}

		reconciler := &NutanixMachineReconciler{
			Client: fakeClient,
		}

		// Call syncVmUUID with vmExtId
		err := reconciler.syncVmUUID(rctx, validUUID2)

		// Verify results
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(nutanixMachine.Status.VmUUID).To(Equal(validUUID1), "VmUUID should remain unchanged when it already matches SystemUUID")
	})

	t.Run("should fall back to vmExtId when SystemUUID is not available", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// Machine without NodeInfo
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: nil,
			},
		}

		// NutanixMachine with empty VmUUID
		nutanixMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: "",
			},
		}

		// Create a fake client
		scheme := runtime.NewScheme()
		_ = infrav1.AddToScheme(scheme)
		_ = capiv1beta2.AddToScheme(scheme)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nutanixMachine).WithStatusSubresource(nutanixMachine).Build()

		rctx := &nctx.MachineContext{
			Context:        ctx,
			Machine:        machine,
			NutanixMachine: nutanixMachine,
		}

		reconciler := &NutanixMachineReconciler{
			Client: fakeClient,
		}

		// Call syncVmUUID with vmExtId
		err := reconciler.syncVmUUID(rctx, validUUID1)

		// Verify results - should set VmUUID from vmExtId
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(nutanixMachine.Status.VmUUID).To(Equal(validUUID1), "VmUUID should be set from vmExtId when SystemUUID is not available")
	})

	t.Run("should fall back to vmExtId when SystemUUID is empty", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// Machine with empty SystemUUID
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: &corev1.NodeSystemInfo{
					SystemUUID: "",
				},
			},
		}

		// NutanixMachine with empty VmUUID
		nutanixMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: "",
			},
		}

		// Create a fake client
		scheme := runtime.NewScheme()
		_ = infrav1.AddToScheme(scheme)
		_ = capiv1beta2.AddToScheme(scheme)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nutanixMachine).WithStatusSubresource(nutanixMachine).Build()

		rctx := &nctx.MachineContext{
			Context:        ctx,
			Machine:        machine,
			NutanixMachine: nutanixMachine,
		}

		reconciler := &NutanixMachineReconciler{
			Client: fakeClient,
		}

		// Call syncVmUUID with vmExtId
		err := reconciler.syncVmUUID(rctx, validUUID1)

		// Verify results - should set VmUUID from vmExtId
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(nutanixMachine.Status.VmUUID).To(Equal(validUUID1), "VmUUID should be set from vmExtId when SystemUUID is empty")
	})

	t.Run("should fall back to vmExtId when SystemUUID is invalid", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// Machine with invalid SystemUUID
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: &corev1.NodeSystemInfo{
					SystemUUID: invalidUUID,
				},
			},
		}

		// NutanixMachine with empty VmUUID
		nutanixMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: "",
			},
		}

		// Create a fake client
		scheme := runtime.NewScheme()
		_ = infrav1.AddToScheme(scheme)
		_ = capiv1beta2.AddToScheme(scheme)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nutanixMachine).WithStatusSubresource(nutanixMachine).Build()

		rctx := &nctx.MachineContext{
			Context:        ctx,
			Machine:        machine,
			NutanixMachine: nutanixMachine,
		}

		reconciler := &NutanixMachineReconciler{
			Client: fakeClient,
		}

		// Call syncVmUUID with vmExtId
		err := reconciler.syncVmUUID(rctx, validUUID1)

		// Verify results - should set VmUUID from vmExtId when SystemUUID is invalid
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(nutanixMachine.Status.VmUUID).To(Equal(validUUID1), "VmUUID should be set from vmExtId when SystemUUID is invalid")
	})

	t.Run("should sync VmUUID from empty to SystemUUID", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// Machine with SystemUUID
		machine := &capiv1beta2.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: capiv1beta2.MachineStatus{
				NodeInfo: &corev1.NodeSystemInfo{
					SystemUUID: validUUID1,
				},
			},
		}

		// NutanixMachine with empty VmUUID
		nutanixMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Status: infrav1.NutanixMachineStatus{
				VmUUID: "",
			},
		}

		// Create a fake client
		scheme := runtime.NewScheme()
		_ = infrav1.AddToScheme(scheme)
		_ = capiv1beta2.AddToScheme(scheme)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nutanixMachine).WithStatusSubresource(nutanixMachine).Build()

		rctx := &nctx.MachineContext{
			Context:        ctx,
			Machine:        machine,
			NutanixMachine: nutanixMachine,
		}

		reconciler := &NutanixMachineReconciler{
			Client: fakeClient,
		}

		// Call syncVmUUID with vmExtId (shouldn't be used since SystemUUID is valid)
		err := reconciler.syncVmUUID(rctx, validUUID2)

		// Verify results
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(nutanixMachine.Status.VmUUID).To(Equal(validUUID1), "VmUUID should be set to SystemUUID (not vmExtId)")
	})
}

func TestProjectPolicyConstants(t *testing.T) {
	assert.Equal(t, "capx.nutanix.com/project-policy", CAPXProjectPolicyAnnotation)
	assert.Equal(t, "default-only", CAPXProjectPolicyDefaultOnly)
	assert.Equal(t, "unrestricted", CAPXProjectPolicyUnrestricted)
	assert.Equal(t, "single-project", CAPXProjectPolicySingleProject)
	assert.Equal(t, "capx.nutanix.com/project-uuid", CAPXProjectUUIDAnnotation)
}

func TestNutanixMachineReconciler_resolveEffectiveProject(t *testing.T) {
	ctx := context.Background()

	t.Run("returns specified project UUID when ProjectRef is set", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		projectExtID := "specified-project-uuid"
		projectName := "test-project"
		mockConvergedClient.MockProjects.EXPECT().Get(ctx, projectExtID).Return(&projectModels.Project{
			ExtId: ptr.To(projectExtID),
			Name:  ptr.To(projectName),
		}, nil)

		reconciler := &NutanixMachineReconciler{}
		rctx := &nctx.MachineContext{
			Context:   ctx,
			PCVersion: "7.6",
			Machine: &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{
				Name: "test-vm",
			}},
			NutanixMachine: &infrav1.NutanixMachine{
				Spec: infrav1.NutanixMachineSpec{
					Project: &infrav1.NutanixResourceIdentifier{
						UUID: &projectExtID,
					},
				},
			},
			ConvergedClient: mockConvergedClient.Client,
		}

		got, err := reconciler.resolveEffectiveProject(rctx)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, projectExtID, *got.ExtID)
		assert.Equal(t, projectName, *got.Name)
	})

	t.Run("returns default project UUID when ProjectRef is nil", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		defaultProjectExtID := "default-project-uuid"
		mockConvergedClient.MockProjects.EXPECT().GetDefaultProject(ctx).Return(&projectModels.Project{
			ExtId: ptr.To(defaultProjectExtID),
		}, nil)

		reconciler := &NutanixMachineReconciler{}
		rctx := &nctx.MachineContext{
			Context:   ctx,
			PCVersion: "7.6",
			Machine: &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{
				Name: "test-vm",
			}},
			NutanixMachine: &infrav1.NutanixMachine{
				Spec: infrav1.NutanixMachineSpec{
					Project: nil,
				},
			},
			ConvergedClient: mockConvergedClient.Client,
		}

		got, err := reconciler.resolveEffectiveProject(rctx)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, defaultProjectExtID, *got.ExtID)
		assert.Equal(t, nctx.InternalProjectName, *got.Name)
	})

	t.Run("returns error when specified project not found", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		projectExtID := "non-existent-project"
		mockConvergedClient.MockProjects.EXPECT().Get(ctx, projectExtID).Return(nil, errors.New("project not found"))

		reconciler := &NutanixMachineReconciler{}
		rctx := &nctx.MachineContext{
			Context:   ctx,
			PCVersion: "7.6",
			Machine: &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{
				Name: "test-vm",
			}},
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
				Spec: infrav1.NutanixMachineSpec{
					Project: &infrav1.NutanixResourceIdentifier{
						UUID: &projectExtID,
					},
				},
			},
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}

		got, err := reconciler.resolveEffectiveProject(rctx)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "error occurred while searching for project")
	})

	t.Run("returns error when default project fetch fails", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockProjects.EXPECT().GetDefaultProject(ctx).Return(nil, errors.New("failed to get default project"))

		reconciler := &NutanixMachineReconciler{}
		rctx := &nctx.MachineContext{
			Context:   ctx,
			PCVersion: "7.6",
			Machine: &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{
				Name: "test-vm",
			}},
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
				Spec: infrav1.NutanixMachineSpec{
					Project: nil,
				},
			},
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}

		got, err := reconciler.resolveEffectiveProject(rctx)
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), "error occurred while getting default project")
	})
}

func TestNutanixMachineReconciler_validateProjectPolicy(t *testing.T) {
	ctx := context.Background()

	t.Run("unrestricted policy allows any project", func(t *testing.T) {
		reconciler := &NutanixMachineReconciler{}
		projectExtID := "any-project-uuid"
		rctx := &nctx.MachineContext{
			Context: ctx,
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			},
			ProjectPolicy: CAPXProjectPolicyUnrestricted,
		}

		err := reconciler.validateProjectPolicy(rctx, &nctx.ProjectInfo{ExtID: &projectExtID, Name: ptr.To("any-project")})
		require.NoError(t, err)
	})

	t.Run("default-only policy allows default project", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		defaultProjectExtID := "default-project-uuid"
		mockConvergedClient.MockProjects.EXPECT().GetDefaultProject(ctx).Return(&projectModels.Project{
			ExtId: ptr.To(defaultProjectExtID),
		}, nil)

		reconciler := &NutanixMachineReconciler{}
		rctx := &nctx.MachineContext{
			Context:   ctx,
			PCVersion: "7.6",
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			},
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
			ProjectPolicy:   CAPXProjectPolicyDefaultOnly,
		}

		err := reconciler.validateProjectPolicy(rctx, &nctx.ProjectInfo{ExtID: &defaultProjectExtID, Name: ptr.To("default-project")})
		require.NoError(t, err)
	})

	t.Run("default-only policy rejects non-default project", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockConvergedClient := NewMockConvergedClient(ctrl)
		defaultProjectExtID := "default-project-uuid"
		nonDefaultProjectExtID := "non-default-project-uuid"
		mockConvergedClient.MockProjects.EXPECT().GetDefaultProject(ctx).Return(&projectModels.Project{
			ExtId: ptr.To(defaultProjectExtID),
		}, nil)

		reconciler := &NutanixMachineReconciler{}
		rctx := &nctx.MachineContext{
			Context:   ctx,
			PCVersion: "7.6",
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			},
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
			ProjectPolicy:   CAPXProjectPolicyDefaultOnly,
		}

		err := reconciler.validateProjectPolicy(rctx, &nctx.ProjectInfo{ExtID: &nonDefaultProjectExtID, Name: ptr.To("non-default-project")})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "project policy violation")
	})

	t.Run("single-project policy with project-uuid allows matching project", func(t *testing.T) {
		reconciler := &NutanixMachineReconciler{}
		projectExtID := "my-project-uuid"
		rctx := &nctx.MachineContext{
			Context:   ctx,
			PCVersion: "7.6",
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			},
			Cluster: &capiv1beta2.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
					Annotations: map[string]string{
						CAPXProjectPolicyAnnotation: CAPXProjectPolicySingleProject,
						CAPXProjectUUIDAnnotation:   projectExtID,
					},
				},
			},
			NutanixCluster: &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}},
			ProjectPolicy:  CAPXProjectPolicySingleProject,
		}

		err := reconciler.validateProjectPolicy(rctx, &nctx.ProjectInfo{ExtID: &projectExtID, Name: ptr.To("my-project")})
		require.NoError(t, err)
	})

	t.Run("single-project policy with project-uuid rejects non-matching project", func(t *testing.T) {
		reconciler := &NutanixMachineReconciler{}
		expectedProjectExtID := "my-project-uuid"
		actualProjectExtID := "different-project-uuid"
		rctx := &nctx.MachineContext{
			Context:   ctx,
			PCVersion: "7.6",
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			},
			Cluster: &capiv1beta2.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
					Annotations: map[string]string{
						CAPXProjectPolicyAnnotation: CAPXProjectPolicySingleProject,
						CAPXProjectUUIDAnnotation:   expectedProjectExtID,
					},
				},
			},
			NutanixCluster: &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}},
			ProjectPolicy:  CAPXProjectPolicySingleProject,
		}

		err := reconciler.validateProjectPolicy(rctx, &nctx.ProjectInfo{ExtID: &actualProjectExtID, Name: ptr.To("different-project")})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "project policy violation")
		assert.Contains(t, err.Error(), `uses project "different-project"`)
	})

	t.Run("single-project policy returns error when project-uuid annotation is missing", func(t *testing.T) {
		reconciler := &NutanixMachineReconciler{}
		projectExtID := "some-project-uuid"
		rctx := &nctx.MachineContext{
			Context:   ctx,
			PCVersion: "7.6",
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			},
			Cluster: &capiv1beta2.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
					Annotations: map[string]string{
						CAPXProjectPolicyAnnotation: CAPXProjectPolicySingleProject,
					},
				},
			},
			NutanixCluster: &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}},
			ProjectPolicy:  CAPXProjectPolicySingleProject,
		}

		err := reconciler.validateProjectPolicy(rctx, &nctx.ProjectInfo{ExtID: &projectExtID, Name: ptr.To("some-project")})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "single-project policy requires")
		assert.Contains(t, err.Error(), CAPXProjectUUIDAnnotation)
	})

	t.Run("invalid policy returns error", func(t *testing.T) {
		reconciler := &NutanixMachineReconciler{}
		projectExtID := "some-project-uuid"
		rctx := &nctx.MachineContext{
			Context: ctx,
			NutanixMachine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			},
			NutanixCluster: &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}},
			ProjectPolicy:  "invalid-policy",
		}

		err := reconciler.validateProjectPolicy(rctx, &nctx.ProjectInfo{ExtID: &projectExtID, Name: ptr.To("some-project")})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid project policy")
	})
}

func TestNutanixMachineReconciler_addVMToProject(t *testing.T) {
	ctx := context.Background()

	t.Run("returns error and sets condition when vm is nil", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		projectName := "proj"
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "default"},
			Spec: infrav1.NutanixMachineSpec{
				Project: &infrav1.NutanixResourceIdentifier{Name: &projectName},
			},
		}
		machine := &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "test-vm"}}
		rctx := &nctx.MachineContext{
			Context:        ctx,
			Machine:        machine,
			NutanixMachine: ntnxMachine,
			NutanixCluster: &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}},
		}
		reconciler := &NutanixMachineReconciler{}
		err := reconciler.addVMToProject(rctx, nil, ptr.To("project-ext-id"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "VM cannot be nil")
	})
}

// vhaVM builds a VM whose Categories reference the given category extIds.
func vhaVM(name string, categoryExtIds ...string) *vmmModels.Vm {
	vm := vmmModels.NewVm()
	vm.Name = ptr.To(name)
	vm.ExtId = ptr.To("vm-" + name)
	refs := make([]vmmModels.CategoryReference, 0, len(categoryExtIds))
	for _, extId := range categoryExtIds {
		refs = append(refs, vmmModels.CategoryReference{ExtId: ptr.To(extId)})
	}
	vm.Categories = refs
	return vm
}

const (
	vhaTestNamespace   = "default"
	vhaTestNtnxCluster = "test-ntnxcluster"
	vhaCatValue0       = "k8s-vha-capx-d1-default-0"
	vhaCatValue1       = "k8s-vha-capx-d1-default-1"
	vhaCatExt0         = "vha-ext-a"
	vhaCatExt1         = "vha-ext-b"
)

// vhaTestNutanixCluster returns a NutanixCluster used as the owner of the vHADomain CRs.
func vhaTestNutanixCluster() *infrav1.NutanixCluster {
	return &infrav1.NutanixCluster{
		TypeMeta:   metav1.TypeMeta{Kind: infrav1.NutanixClusterKind, APIVersion: infrav1.GroupVersion.String()},
		ObjectMeta: metav1.ObjectMeta{Name: vhaTestNtnxCluster, Namespace: vhaTestNamespace, UID: "ntnx-cluster-uid"},
	}
}

// vhaOwnedDomain returns a NutanixVirtualHADomain owned by the given NutanixCluster whose
// cluster-scope movement group maps the two vHADomain categories (key k8s-vha-native-site).
func vhaOwnedDomain(ncl *infrav1.NutanixCluster) *infrav1.NutanixVirtualHADomain {
	return &infrav1.NutanixVirtualHADomain{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "d1",
			Namespace: vhaTestNamespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: infrav1.GroupVersion.String(),
				Kind:       infrav1.NutanixClusterKind,
				Name:       ncl.Name,
				UID:        ncl.UID,
			}},
		},
		Spec: infrav1.NutanixVirtualHADomainSpec{
			MovementGroups: []infrav1.NutanixMovementGroup{{
				Name: clusterScopeMovementGroupName,
				CategoryRecoveryPlans: []infrav1.NutanixCategoryRecoveryPlan{
					{
						Category:         infrav1.NutanixCategoryIdentifier{Key: VHADomainDefaultCategoryKey, Value: vhaCatValue0},
						FailureDomainRef: corev1.LocalObjectReference{Name: "fd-0"},
					},
					{
						Category:         infrav1.NutanixCategoryIdentifier{Key: VHADomainDefaultCategoryKey, Value: vhaCatValue1},
						FailureDomainRef: corev1.LocalObjectReference{Name: "fd-1"},
					},
				},
			}},
		},
	}
}

// expectVHACategoryLookups wires the per-category getCategory (Categories.List by key+value) lookups
// for the cluster's vHADomain CR, resolving each value to its extId. This mirrors the targeted
// lookups the check performs instead of listing every "k8s-vha-native-site" category in PC.
func expectVHACategoryLookups(mockClient *MockConvergedClientWrapper) {
	byValue := map[string]string{
		vhaCatValue0: vhaCatExt0,
		vhaCatValue1: vhaCatExt1,
	}
	mockClient.MockCategories.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, opts ...converged.ODataOption) ([]prismModels.Category, error) {
			for value, extId := range byValue {
				if filterContains(opts, "value eq '"+value+"'") {
					return []prismModels.Category{{
						ExtId: ptr.To(extId),
						Key:   ptr.To(VHADomainDefaultCategoryKey),
						Value: ptr.To(value),
					}}, nil
				}
			}
			return []prismModels.Category{}, nil
		},
	).AnyTimes()
}

// filterContains reports whether the OData filter built from opts contains sub.
func filterContains(opts []converged.ODataOption, sub string) bool {
	params, err := v4Converged.OptsToV4ODataParams(opts...)
	if err != nil || params.Filter == nil {
		return false
	}
	return strings.Contains(*params.Filter, sub)
}

// TestCountVMVHADomainCategories asserts that only the categories belonging to the cluster's vHADomain
// CR (key "k8s-vha-native-site") are counted, regardless of any other categories assigned to the VM.
// This is the core of the implicit CSI/NKP k8s-HA contract: the count must be exactly 1 for a Metro VM.
func TestCountVMVHADomainCategories(t *testing.T) {
	const otherExt = "other-ext-1"

	tests := []struct {
		name string
		vm   *vmmModels.Vm
		want int
	}{
		{
			name: "no categories",
			vm:   vhaVM("n0"),
			want: 0,
		},
		{
			name: "only non-vha categories",
			vm:   vhaVM("n1", otherExt, "other-ext-2"),
			want: 0,
		},
		{
			name: "exactly one vha category (contract satisfied)",
			vm:   vhaVM("n2", otherExt, vhaCatExt0),
			want: 1,
		},
		{
			name: "two vha categories (contract violated)",
			vm:   vhaVM("n3", vhaCatExt0, vhaCatExt1, otherExt),
			want: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			ctx := context.Background()
			mockClient := NewMockConvergedClient(ctrl)
			expectVHACategoryLookups(mockClient)

			ncl := vhaTestNutanixCluster()
			ctlClient := newVHACtlClient(t, ncl, vhaOwnedDomain(ncl))

			rctx := &nctx.MachineContext{
				Context:         ctx,
				ConvergedClient: mockClient.Client,
				NutanixCluster:  ncl,
			}

			got, err := countVMVHADomainCategories(rctx, ctlClient, tt.vm)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCountVMVHADomainCategories_CategoryLookupError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx := context.Background()
	mockClient := NewMockConvergedClient(ctrl)
	mockClient.MockCategories.EXPECT().List(ctx, gomock.Any()).Return(nil, errors.New("boom")).AnyTimes()

	ncl := vhaTestNutanixCluster()
	ctlClient := newVHACtlClient(t, ncl, vhaOwnedDomain(ncl))

	rctx := &nctx.MachineContext{
		Context:         ctx,
		ConvergedClient: mockClient.Client,
		NutanixCluster:  ncl,
	}

	_, err := countVMVHADomainCategories(rctx, ctlClient, vhaVM("n", vhaCatExt0))
	require.Error(t, err)
}

// newVHACtlClient builds a fake controller-runtime client seeded with the given objects.
func newVHACtlClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	require.NoError(t, capiv1beta2.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// TestCheckVHADomainCategory enforces the implicit CSI/NKP k8s-HA contract at reconcile time: a Metro
// VM must carry one and only one category with the vHADomain key "k8s-vha-native-site" belonging to
// the cluster's vHADomain CR. The check is a no-op for non-Metro machines.
func TestCheckVHADomainCategory(t *testing.T) {
	const otherExt = "other-ext-1"

	tests := []struct {
		name          string
		failureDomain string
		vm            *vmmModels.Vm
		expectLookups bool
		wantErr       bool
	}{
		{
			name:          "non-metro machine is a no-op",
			failureDomain: "some-zone",
			vm:            vhaVM("n", vhaCatExt0, vhaCatExt1),
			expectLookups: false,
			wantErr:       false,
		},
		{
			name:          "metro VM with exactly one vha category passes",
			failureDomain: metroFailureDomainPrefix + "metro-1",
			vm:            vhaVM("n", otherExt, vhaCatExt0),
			expectLookups: true,
			wantErr:       false,
		},
		{
			name:          "metro VM with no vha category fails",
			failureDomain: metroFailureDomainPrefix + "metro-1",
			vm:            vhaVM("n", otherExt),
			expectLookups: true,
			wantErr:       true,
		},
		{
			name:          "metro VM with two vha categories fails",
			failureDomain: metroFailureDomainPrefix + "metro-1",
			vm:            vhaVM("n", vhaCatExt0, vhaCatExt1),
			expectLookups: true,
			wantErr:       true,
		},
		{
			name:          "metroSite VM with exactly one vha category passes",
			failureDomain: metroSiteFailureDomainPrefix + "site-1",
			vm:            vhaVM("n", vhaCatExt0),
			expectLookups: true,
			wantErr:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			ctx := context.Background()
			mockClient := NewMockConvergedClient(ctrl)
			if tt.expectLookups {
				expectVHACategoryLookups(mockClient)
			}

			ncl := vhaTestNutanixCluster()
			ctlClient := newVHACtlClient(t, ncl, vhaOwnedDomain(ncl))

			rctx := &nctx.MachineContext{
				Context:         ctx,
				ConvergedClient: mockClient.Client,
				NutanixCluster:  ncl,
				Machine: &capiv1beta2.Machine{
					ObjectMeta: metav1.ObjectMeta{Name: "n", Namespace: vhaTestNamespace},
					Spec:       capiv1beta2.MachineSpec{FailureDomain: tt.failureDomain},
				},
			}

			r := &NutanixMachineReconciler{Client: ctlClient}
			err := r.checkVHADomainCategory(rctx, tt.vm)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGetMetroSiteFailureDomainSpec_UsesActiveSiteButPreservesNativeLabel(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	g := NewWithT(t)

	const (
		ns          = "default"
		metroName   = "metro-a"
		metroSite   = "metrosite-a"
		fd0Name     = "fd-0"
		fd1Name     = "fd-1"
		fd0PEUUID   = "00000000-0000-0000-0000-000000000010"
		fd1PEUUID   = "00000000-0000-0000-0000-000000000011"
		recoveryPID = "rp-native-fd0"
	)

	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	g.Expect(capiv1beta2.AddToScheme(scheme)).To(Succeed())

	fd0 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd0Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd0PEUUID)},
		},
	}
	fd1 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd1Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd1PEUUID)},
		},
	}
	metro := &infrav1.NutanixMetro{
		ObjectMeta: metav1.ObjectMeta{Name: metroName, Namespace: ns},
		Spec: infrav1.NutanixMetroSpec{
			FailureDomains: []corev1.LocalObjectReference{{Name: fd0Name}, {Name: fd1Name}},
		},
	}
	metrositeObj := &infrav1.NutanixMetroSite{
		ObjectMeta: metav1.ObjectMeta{Name: metroSite, Namespace: ns},
		Spec: infrav1.NutanixMetroSiteSpec{
			MetroRef:               corev1.LocalObjectReference{Name: metroName},
			PreferredFailureDomain: corev1.LocalObjectReference{Name: fd0Name},
		},
	}
	nutanixCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-a", Namespace: ns, UID: "cluster-uid"},
	}
	vha := &infrav1.NutanixVirtualHADomain{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vha-a",
			Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: infrav1.GroupVersion.String(),
				Kind:       infrav1.NutanixClusterKind,
				Name:       nutanixCluster.Name,
				UID:        nutanixCluster.UID,
			}},
		},
		Spec: infrav1.NutanixVirtualHADomainSpec{
			MetroRef: corev1.LocalObjectReference{Name: metroName},
			MovementGroups: []infrav1.NutanixMovementGroup{{
				Name: clusterScopeMovementGroupName,
				CategoryRecoveryPlans: []infrav1.NutanixCategoryRecoveryPlan{
					{
						FailureDomainRef: corev1.LocalObjectReference{Name: fd0Name},
						RecoveryPlan:     infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(recoveryPID)},
					},
				},
			}},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(fd0, fd1, metro, metrositeObj, nutanixCluster, vha).Build()

	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd0PEUUID).Return(
		&clustermgmtconfig.Cluster{ExtId: ptr.To(fd0PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(true)}}, nil,
	).AnyTimes()
	mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd1PEUUID).Return(
		&clustermgmtconfig.Cluster{ExtId: ptr.To(fd1PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(true)}}, nil,
	).AnyTimes()

	mockV3Client := mocknutanixv3.NewMockService(ctrl)
	mockV3Client.EXPECT().ListRecoveryPlanJobs(gomock.Any(), gomock.Any()).Return(
		&prismclientv3.RecoveryPlanJobListResponse{
			Entities: []*prismclientv3.RecoveryPlanJobIntentResponse{newRecoveryPlanJobIntentResponse(recoveryPID, fd1PEUUID)},
		}, nil,
	)

	rctx := &nctx.MachineContext{
		Context:         context.Background(),
		NutanixClient:   &prismclientv3.Client{V3: mockV3Client},
		ConvergedClient: mockConvergedClient.Client,
		Cluster:         &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a", Namespace: ns}},
		Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "machine-a", Namespace: ns}},
		NutanixCluster:  nutanixCluster,
		NutanixMachine:  &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: "nm-a", Namespace: ns}},
	}

	reconciler := &NutanixMachineReconciler{Client: fakeClient}
	fdSpec, err := reconciler.getMetroSiteFailureDomainSpec(rctx, metroSite)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ptr.Deref(fdSpec.PrismElementCluster.UUID, "")).To(Equal(fd1PEUUID))
	g.Expect(rctx.NutanixMachine.Labels[metroNativeFailureDomainLabelKey]).To(Equal(fd0Name))
	g.Expect(ptr.Deref(rctx.Datastore[nctx.MetroPreferredFailureDomainName], "")).To(Equal(fd0Name))
}

func TestGetMetroFailureDomainSpec_UsesActiveSiteButPreservesNativeLabel(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	g := NewWithT(t)

	const (
		ns          = "default"
		metroName   = "metro-b"
		fd0Name     = "fd-0"
		fd1Name     = "fd-1"
		fd0PEUUID   = "00000000-0000-0000-0000-000000000020"
		fd1PEUUID   = "00000000-0000-0000-0000-000000000021"
		recoveryPID = "rp-native-fd0-b"
	)

	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	g.Expect(capiv1beta2.AddToScheme(scheme)).To(Succeed())

	fd0 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd0Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd0PEUUID)},
		},
	}
	fd1 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd1Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd1PEUUID)},
		},
	}
	metro := &infrav1.NutanixMetro{
		ObjectMeta: metav1.ObjectMeta{Name: metroName, Namespace: ns},
		Spec: infrav1.NutanixMetroSpec{
			FailureDomains: []corev1.LocalObjectReference{{Name: fd0Name}, {Name: fd1Name}},
		},
	}
	nutanixCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-b", Namespace: ns, UID: "cluster-uid-b"},
	}
	vha := &infrav1.NutanixVirtualHADomain{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vha-b",
			Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: infrav1.GroupVersion.String(),
				Kind:       infrav1.NutanixClusterKind,
				Name:       nutanixCluster.Name,
				UID:        nutanixCluster.UID,
			}},
		},
		Spec: infrav1.NutanixVirtualHADomainSpec{
			MetroRef: corev1.LocalObjectReference{Name: metroName},
			MovementGroups: []infrav1.NutanixMovementGroup{{
				Name: clusterScopeMovementGroupName,
				CategoryRecoveryPlans: []infrav1.NutanixCategoryRecoveryPlan{
					{
						FailureDomainRef: corev1.LocalObjectReference{Name: fd0Name},
						RecoveryPlan:     infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(recoveryPID)},
					},
				},
			}},
		},
	}
	currentNM := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nm-b",
			Namespace: ns,
			Labels: map[string]string{
				capiv1beta2.ClusterNameLabel: "cluster-b",
			},
		},
	}
	currentMachine := &capiv1beta2.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine-b",
			Namespace: ns,
			Labels: map[string]string{
				capiv1beta2.ClusterNameLabel: "cluster-b",
			},
		},
		Spec: capiv1beta2.MachineSpec{
			InfrastructureRef: capiv1beta2.ContractVersionedObjectReference{Name: "nm-b"},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(fd0, fd1, metro, nutanixCluster, vha, currentNM, currentMachine).Build()

	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd0PEUUID).Return(
		&clustermgmtconfig.Cluster{ExtId: ptr.To(fd0PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(true)}}, nil,
	).AnyTimes()
	mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd1PEUUID).Return(
		&clustermgmtconfig.Cluster{ExtId: ptr.To(fd1PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(true)}}, nil,
	).AnyTimes()

	mockV3Client := mocknutanixv3.NewMockService(ctrl)
	mockV3Client.EXPECT().ListRecoveryPlanJobs(gomock.Any(), gomock.Any()).Return(
		&prismclientv3.RecoveryPlanJobListResponse{
			Entities: []*prismclientv3.RecoveryPlanJobIntentResponse{newRecoveryPlanJobIntentResponse(recoveryPID, fd1PEUUID)},
		}, nil,
	)

	rctx := &nctx.MachineContext{
		Context:         context.Background(),
		NutanixClient:   &prismclientv3.Client{V3: mockV3Client},
		ConvergedClient: mockConvergedClient.Client,
		Cluster:         &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-b", Namespace: ns}},
		Machine:         currentMachine,
		NutanixCluster:  nutanixCluster,
		NutanixMachine:  currentNM,
	}

	reconciler := &NutanixMachineReconciler{Client: fakeClient, APIReader: fakeClient}
	fdSpec, err := reconciler.getMetroFailureDomainSpec(rctx, metroName)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ptr.Deref(fdSpec.PrismElementCluster.UUID, "")).To(Equal(fd1PEUUID))
	g.Expect(rctx.NutanixMachine.Labels[metroNativeFailureDomainLabelKey]).To(Equal(fd0Name))
	g.Expect(ptr.Deref(rctx.Datastore[nctx.MetroPreferredFailureDomainName], "")).To(Equal(fd0Name))
}

// TestGetMetroFailureDomainSpec_PinnedNativeFallsBackToHealthySite verifies that a machine already
// carrying the native-failuredomain label does not get stuck on its native site when that site's PE
// is unhealthy. The native label must stay pinned (it is the machine's home), but placement for this
// reconcile must fall back to the paired, healthy failureDomain instead of erroring until the native
// PE recovers.
func TestGetMetroFailureDomainSpec_PinnedNativeFallsBackToHealthySite(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	g := NewWithT(t)

	const (
		ns        = "default"
		metroName = "metro-pin"
		fd0Name   = "fd-0"
		fd1Name   = "fd-1"
		fd0PEUUID = "00000000-0000-0000-0000-000000000030"
		fd1PEUUID = "00000000-0000-0000-0000-000000000031"
	)

	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	g.Expect(capiv1beta2.AddToScheme(scheme)).To(Succeed())

	fd0 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd0Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd0PEUUID)},
		},
	}
	fd1 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd1Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd1PEUUID)},
		},
	}
	metro := &infrav1.NutanixMetro{
		ObjectMeta: metav1.ObjectMeta{Name: metroName, Namespace: ns},
		Spec: infrav1.NutanixMetroSpec{
			FailureDomains: []corev1.LocalObjectReference{{Name: fd0Name}, {Name: fd1Name}},
		},
	}
	nutanixCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-pin", Namespace: ns, UID: "cluster-uid-pin"},
	}
	// The machine is already pinned to fd0 via the native-failuredomain label.
	currentNM := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nm-pin",
			Namespace: ns,
			Labels: map[string]string{
				capiv1beta2.ClusterNameLabel:     "cluster-pin",
				metroNativeFailureDomainLabelKey: fd0Name,
			},
		},
	}
	currentMachine := &capiv1beta2.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine-pin",
			Namespace: ns,
			Labels:    map[string]string{capiv1beta2.ClusterNameLabel: "cluster-pin"},
		},
		Spec: capiv1beta2.MachineSpec{
			InfrastructureRef: capiv1beta2.ContractVersionedObjectReference{Name: "nm-pin"},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(fd0, fd1, metro, nutanixCluster, currentNM, currentMachine).Build()

	mockConvergedClient := NewMockConvergedClient(ctrl)
	// fd0 (native) PE is unhealthy: its lookup fails, so validation of the native site fails.
	mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd0PEUUID).Return(
		nil, fmt.Errorf("prism element %s is unavailable", fd0PEUUID),
	).AnyTimes()
	// fd1 (paired) PE is healthy.
	mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd1PEUUID).Return(
		&clustermgmtconfig.Cluster{ExtId: ptr.To(fd1PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(true)}}, nil,
	).AnyTimes()

	rctx := &nctx.MachineContext{
		Context:         context.Background(),
		ConvergedClient: mockConvergedClient.Client,
		Cluster:         &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-pin", Namespace: ns}},
		Machine:         currentMachine,
		NutanixCluster:  nutanixCluster,
		NutanixMachine:  currentNM,
	}

	reconciler := &NutanixMachineReconciler{Client: fakeClient, APIReader: fakeClient}
	fdSpec, err := reconciler.getMetroFailureDomainSpec(rctx, metroName)
	g.Expect(err).ToNot(HaveOccurred())
	// Placement falls back to the healthy paired site...
	g.Expect(ptr.Deref(fdSpec.PrismElementCluster.UUID, "")).To(Equal(fd1PEUUID))
	// ...but the native identity stays pinned to fd0.
	g.Expect(rctx.NutanixMachine.Labels[metroNativeFailureDomainLabelKey]).To(Equal(fd0Name))
	g.Expect(ptr.Deref(rctx.Datastore[nctx.MetroPreferredFailureDomainName], "")).To(Equal(fd0Name))
}

func TestGetMetroSiteFailureDomainSpec_FallbacksToNativeWhenRecoveryPlanJobLookupFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	g := NewWithT(t)

	const (
		ns          = "default"
		metroName   = "metro-c"
		metroSite   = "metrosite-c"
		fd0Name     = "fd-0"
		fd1Name     = "fd-1"
		fd0PEUUID   = "00000000-0000-0000-0000-000000000030"
		fd1PEUUID   = "00000000-0000-0000-0000-000000000031"
		recoveryPID = "rp-native-fd0-c"
	)

	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	g.Expect(capiv1beta2.AddToScheme(scheme)).To(Succeed())

	fd0 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd0Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd0PEUUID)},
		},
	}
	fd1 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd1Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd1PEUUID)},
		},
	}
	metro := &infrav1.NutanixMetro{
		ObjectMeta: metav1.ObjectMeta{Name: metroName, Namespace: ns},
		Spec: infrav1.NutanixMetroSpec{
			FailureDomains: []corev1.LocalObjectReference{{Name: fd0Name}, {Name: fd1Name}},
		},
	}
	metrositeObj := &infrav1.NutanixMetroSite{
		ObjectMeta: metav1.ObjectMeta{Name: metroSite, Namespace: ns},
		Spec: infrav1.NutanixMetroSiteSpec{
			MetroRef:               corev1.LocalObjectReference{Name: metroName},
			PreferredFailureDomain: corev1.LocalObjectReference{Name: fd0Name},
		},
	}
	nutanixCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-c", Namespace: ns, UID: "cluster-uid-c"},
	}
	vha := &infrav1.NutanixVirtualHADomain{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vha-c",
			Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: infrav1.GroupVersion.String(),
				Kind:       infrav1.NutanixClusterKind,
				Name:       nutanixCluster.Name,
				UID:        nutanixCluster.UID,
			}},
		},
		Spec: infrav1.NutanixVirtualHADomainSpec{
			MetroRef: corev1.LocalObjectReference{Name: metroName},
			MovementGroups: []infrav1.NutanixMovementGroup{{
				Name: clusterScopeMovementGroupName,
				CategoryRecoveryPlans: []infrav1.NutanixCategoryRecoveryPlan{
					{
						FailureDomainRef: corev1.LocalObjectReference{Name: fd0Name},
						RecoveryPlan:     infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(recoveryPID)},
					},
				},
			}},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(fd0, fd1, metro, metrositeObj, nutanixCluster, vha).Build()

	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd0PEUUID).Return(
		&clustermgmtconfig.Cluster{ExtId: ptr.To(fd0PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(true)}}, nil,
	).AnyTimes()

	mockV3Client := mocknutanixv3.NewMockService(ctrl)
	mockV3Client.EXPECT().ListRecoveryPlanJobs(gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("temporary prism error"))

	rctx := &nctx.MachineContext{
		Context:         context.Background(),
		NutanixClient:   &prismclientv3.Client{V3: mockV3Client},
		ConvergedClient: mockConvergedClient.Client,
		Cluster:         &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c", Namespace: ns}},
		Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "machine-c", Namespace: ns}},
		NutanixCluster:  nutanixCluster,
		NutanixMachine:  &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: "nm-c", Namespace: ns}},
	}

	reconciler := &NutanixMachineReconciler{Client: fakeClient}
	fdSpec, err := reconciler.getMetroSiteFailureDomainSpec(rctx, metroSite)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ptr.Deref(fdSpec.PrismElementCluster.UUID, "")).To(Equal(fd0PEUUID))
	g.Expect(rctx.NutanixMachine.Labels[metroNativeFailureDomainLabelKey]).To(Equal(fd0Name))
	g.Expect(ptr.Deref(rctx.Datastore[nctx.MetroPreferredFailureDomainName], "")).To(Equal(fd0Name))
}

func TestGetMetroSiteFailureDomainSpec_EmptyRecoveryPlanJobPlacesOnPairedSiteWhenNativePEUnavailable(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	g := NewWithT(t)

	const (
		ns          = "default"
		metroName   = "metro-empty-rpj"
		metroSite   = "metrosite-empty-rpj"
		fd0Name     = "fd-0"
		fd1Name     = "fd-1"
		fd0PEUUID   = "00000000-0000-0000-0000-000000000040"
		fd1PEUUID   = "00000000-0000-0000-0000-000000000041"
		recoveryPID = "rp-native-fd0-empty"
	)

	_, fd1, fakeClient, nutanixCluster := metroSitePlacementObjects(t, ns, metroName, metroSite, fd0Name, fd1Name, fd0PEUUID, fd1PEUUID, recoveryPID, "cluster-empty-rpj")

	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd0PEUUID).Return(
		&clustermgmtconfig.Cluster{ExtId: ptr.To(fd0PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(false)}}, nil,
	).AnyTimes()
	mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd1PEUUID).Return(
		&clustermgmtconfig.Cluster{ExtId: ptr.To(fd1PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(true)}}, nil,
	).AnyTimes()

	mockV3Client := mocknutanixv3.NewMockService(ctrl)
	mockV3Client.EXPECT().ListRecoveryPlanJobs(gomock.Any(), gomock.Any()).Return(&prismclientv3.RecoveryPlanJobListResponse{}, nil)

	rctx := &nctx.MachineContext{
		Context:         context.Background(),
		NutanixClient:   &prismclientv3.Client{V3: mockV3Client},
		ConvergedClient: mockConvergedClient.Client,
		Cluster:         &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: nutanixCluster.Name, Namespace: ns}},
		Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: "machine-empty-rpj", Namespace: ns}},
		NutanixCluster:  nutanixCluster,
		NutanixMachine:  &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Name: "nm-empty-rpj", Namespace: ns}},
	}

	reconciler := &NutanixMachineReconciler{Client: fakeClient}
	fdSpec, err := reconciler.getMetroSiteFailureDomainSpec(rctx, metroSite)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(ptr.Deref(fdSpec.PrismElementCluster.UUID, "")).To(Equal(fd1PEUUID))
	g.Expect(rctx.NutanixMachine.Labels[metroNativeFailureDomainLabelKey]).To(Equal(fd0Name))
	g.Expect(ptr.Deref(rctx.Datastore[nctx.MetroPreferredFailureDomainName], "")).To(Equal(fd0Name))
	g.Expect(rctx.NutanixMachine.Annotations[metroActivePlacementPEAnnotation]).To(Equal(fd1.Spec.PrismElementCluster.String()))
}

func TestResolveMetroPlacementFailureDomainFromRecoveryPlanJob_EmptyJob(t *testing.T) {
	const (
		ns          = "default"
		metroName   = "metro-empty-rpj-resolver"
		metroSite   = "metrosite-empty-rpj-resolver"
		fd0Name     = "fd-0"
		fd1Name     = "fd-1"
		fd0PEUUID   = "00000000-0000-0000-0000-000000000050"
		fd1PEUUID   = "00000000-0000-0000-0000-000000000051"
		recoveryPID = "rp-native-fd0-resolver"
	)

	tests := []struct {
		name         string
		nativePE     *clustermgmtconfig.Cluster
		nativeGetErr error
		fdObjs       func(fd0, fd1 *infrav1.NutanixFailureDomain) []*infrav1.NutanixFailureDomain
		wantName     string
	}{
		{
			name:     "available native PE stays unset so the caller keeps the native site",
			nativePE: &clustermgmtconfig.Cluster{ExtId: ptr.To(fd0PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(true)}},
		},
		{
			name:     "missing isAvailable stays unset",
			nativePE: &clustermgmtconfig.Cluster{ExtId: ptr.To(fd0PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{}},
		},
		{
			name:     "missing cluster config stays unset",
			nativePE: &clustermgmtconfig.Cluster{ExtId: ptr.To(fd0PEUUID)},
		},
		{
			name:         "availability lookup error stays unset",
			nativeGetErr: fmt.Errorf("temporary prism error"),
		},
		{
			name:     "unavailable native PE returns the paired failure domain",
			nativePE: &clustermgmtconfig.Cluster{ExtId: ptr.To(fd0PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(false)}},
			wantName: fd1Name,
		},
		{
			name:     "unavailable native PE with no paired failure domain stays unset",
			nativePE: &clustermgmtconfig.Cluster{ExtId: ptr.To(fd0PEUUID), Config: &clustermgmtconfig.ClusterConfigReference{IsAvailable: ptr.To(false)}},
			fdObjs: func(fd0, _ *infrav1.NutanixFailureDomain) []*infrav1.NutanixFailureDomain {
				return []*infrav1.NutanixFailureDomain{fd0}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			g := NewWithT(t)

			fd0, fd1, fakeClient, nutanixCluster := metroSitePlacementObjects(t, ns, metroName, metroSite, fd0Name, fd1Name, fd0PEUUID, fd1PEUUID, recoveryPID, "cluster-empty-rpj-resolver")

			mockConvergedClient := NewMockConvergedClient(mockCtrl)
			mockConvergedClient.MockClusters.EXPECT().Get(gomock.Any(), fd0PEUUID).Return(tt.nativePE, tt.nativeGetErr)

			mockV3Client := mocknutanixv3.NewMockService(mockCtrl)
			mockV3Client.EXPECT().ListRecoveryPlanJobs(gomock.Any(), gomock.Any()).Return(&prismclientv3.RecoveryPlanJobListResponse{}, nil)

			rctx := &nctx.MachineContext{
				Context:         context.Background(),
				NutanixClient:   &prismclientv3.Client{V3: mockV3Client},
				ConvergedClient: mockConvergedClient.Client,
				NutanixCluster:  nutanixCluster,
			}
			fdObjs := []*infrav1.NutanixFailureDomain{fd0, fd1}
			if tt.fdObjs != nil {
				fdObjs = tt.fdObjs(fd0, fd1)
			}

			reconciler := &NutanixMachineReconciler{Client: fakeClient}
			got, err := reconciler.resolveMetroPlacementFailureDomainFromRecoveryPlanJob(rctx, metroName, fd0, fdObjs)
			g.Expect(err).ToNot(HaveOccurred())
			if tt.wantName == "" {
				g.Expect(got).To(BeNil())
				return
			}
			g.Expect(got).ToNot(BeNil())
			g.Expect(got.Name).To(Equal(tt.wantName))
		})
	}
}

func metroSitePlacementObjects(
	t *testing.T,
	ns, metroName, metroSite, fd0Name, fd1Name, fd0PEUUID, fd1PEUUID, recoveryPID, clusterName string,
) (*infrav1.NutanixFailureDomain, *infrav1.NutanixFailureDomain, client.Client, *infrav1.NutanixCluster) {
	t.Helper()
	g := NewWithT(t)

	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	g.Expect(capiv1beta2.AddToScheme(scheme)).To(Succeed())

	fd0 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd0Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd0PEUUID)},
		},
	}
	fd1 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd1Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(fd1PEUUID)},
		},
	}
	metro := &infrav1.NutanixMetro{
		ObjectMeta: metav1.ObjectMeta{Name: metroName, Namespace: ns},
		Spec: infrav1.NutanixMetroSpec{
			FailureDomains: []corev1.LocalObjectReference{{Name: fd0Name}, {Name: fd1Name}},
		},
	}
	metrositeObj := &infrav1.NutanixMetroSite{
		ObjectMeta: metav1.ObjectMeta{Name: metroSite, Namespace: ns},
		Spec: infrav1.NutanixMetroSiteSpec{
			MetroRef:               corev1.LocalObjectReference{Name: metroName},
			PreferredFailureDomain: corev1.LocalObjectReference{Name: fd0Name},
		},
	}
	nutanixCluster := &infrav1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns, UID: apitypes.UID(clusterName)},
	}
	vha := &infrav1.NutanixVirtualHADomain{
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterName + "-vha",
			Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: infrav1.GroupVersion.String(),
				Kind:       infrav1.NutanixClusterKind,
				Name:       nutanixCluster.Name,
				UID:        nutanixCluster.UID,
			}},
		},
		Spec: infrav1.NutanixVirtualHADomainSpec{
			MetroRef: corev1.LocalObjectReference{Name: metroName},
			MovementGroups: []infrav1.NutanixMovementGroup{{
				Name: clusterScopeMovementGroupName,
				CategoryRecoveryPlans: []infrav1.NutanixCategoryRecoveryPlan{
					{
						FailureDomainRef: corev1.LocalObjectReference{Name: fd0Name},
						RecoveryPlan:     infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(recoveryPID)},
					},
				},
			}},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(fd0, fd1, metro, metrositeObj, nutanixCluster, vha).Build()
	return fd0, fd1, fakeClient, nutanixCluster
}

func newRecoveryPlanJobIntentResponse(recoveryPlanUUID, activePEUUID string) *prismclientv3.RecoveryPlanJobIntentResponse {
	return &prismclientv3.RecoveryPlanJobIntentResponse{
		Status: &prismclientv3.RecoveryPlanJobDefStatus{
			Resources: &prismclientv3.RecoveryPlanJobResources{
				RecoveryPlanReference: &prismclientv3.Reference{UUID: ptr.To(recoveryPlanUUID)},
				ExecutionParameters: &prismclientv3.RecoveryPlanJobResourcesExecutionParameters{
					RecoveryAvailabilityZoneList: []*prismclientv3.AvailabilityZoneList{{
						ClusterReferenceList: []*prismclientv3.Reference{{UUID: ptr.To(activePEUUID)}},
					}},
				},
			},
		},
	}
}

func TestSetFailureDomainCustomAttributes(t *testing.T) {
	tests := []struct {
		name           string
		rctx           *nctx.MachineContext
		vm             *vmmModels.Vm
		wantAttrs      []string
		wantAttrsEmpty bool
	}{
		{
			name:           "nil machine context is a no-op",
			vm:             vmmModels.NewVm(),
			rctx:           nil,
			wantAttrsEmpty: true,
		},
		{
			name:           "nil machine is a no-op",
			vm:             vmmModels.NewVm(),
			rctx:           &nctx.MachineContext{},
			wantAttrsEmpty: true,
		},
		{
			name: "nil vm is a no-op",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroFailureDomainPrefix + "metro-ab"},
				},
			},
			vm:             nil,
			wantAttrsEmpty: true,
		},
		{
			name: "empty failure domain is a no-op",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: ""},
				},
				Datastore: map[string]*string{nctx.MetroPreferredPE: ptr.To("pe-a")},
			},
			vm:             vmmModels.NewVm(),
			wantAttrsEmpty: true,
		},
		{
			name: "traditional failure domain stamps failure-domain only",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: "some-zone"},
				},
				Datastore: map[string]*string{nctx.MetroPreferredPE: ptr.To("pe-a")},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + "some-zone",
			},
		},
		{
			name: "metro stamps full failure-domain and preferred PE",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroFailureDomainPrefix + "metro-ab"},
				},
				Datastore: map[string]*string{nctx.MetroPreferredPE: ptr.To("pe-a")},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + metroFailureDomainPrefix + "metro-ab",
				vmCustomAttributePrefix4MetroPreferredPE + "pe-a",
			},
		},
		{
			name: "metro stamps full failure-domain even without preferred PE",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroFailureDomainPrefix + "metro-ab"},
				},
				Datastore: map[string]*string{},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + metroFailureDomainPrefix + "metro-ab",
			},
		},
		{
			name: "metro ignores empty preferred PE",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroFailureDomainPrefix + "metro-ab"},
				},
				Datastore: map[string]*string{nctx.MetroPreferredPE: ptr.To("")},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + metroFailureDomainPrefix + "metro-ab",
			},
		},
		{
			name: "metrosite stamps full failure-domain, group label, and preferred PE",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroSiteFailureDomainPrefix + "site-a"},
				},
				Datastore: map[string]*string{
					nctx.MetroPreferredPE:        ptr.To("pe-a"),
					nctx.MetroNodeGroupNameLabel: ptr.To("workers"),
				},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + metroSiteFailureDomainPrefix + "site-a",
				vmCustomAttributePrefix4MetroNodeGroupNameLabel + "workers",
				vmCustomAttributePrefix4MetroPreferredPE + "pe-a",
			},
		},
		{
			name: "metrosite stamps full failure-domain without optional group label",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroSiteFailureDomainPrefix + "site-b"},
				},
				Datastore: map[string]*string{nctx.MetroPreferredPE: ptr.To("pe-b")},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + metroSiteFailureDomainPrefix + "site-b",
				vmCustomAttributePrefix4MetroPreferredPE + "pe-b",
			},
		},
		{
			name: "metrosite ignores empty group label",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroSiteFailureDomainPrefix + "site-c"},
				},
				Datastore: map[string]*string{
					nctx.MetroPreferredPE:        ptr.To("pe-c"),
					nctx.MetroNodeGroupNameLabel: ptr.To(""),
				},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + metroSiteFailureDomainPrefix + "site-c",
				vmCustomAttributePrefix4MetroPreferredPE + "pe-c",
			},
		},
		{
			name: "metrosite stamps full failure-domain alone when datastore is empty",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroSiteFailureDomainPrefix + "site-d"},
				},
				Datastore: map[string]*string{},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + metroSiteFailureDomainPrefix + "site-d",
			},
		},
		{
			name: "metro prefix-only failure domain still stamps identity",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroFailureDomainPrefix},
				},
				Datastore: map[string]*string{},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + metroFailureDomainPrefix,
			},
		},
		{
			name: "metrosite prefix-only failure domain stamps identity and preferred PE",
			rctx: &nctx.MachineContext{
				Machine: &capiv1beta2.Machine{
					Spec: capiv1beta2.MachineSpec{FailureDomain: metroSiteFailureDomainPrefix},
				},
				Datastore: map[string]*string{nctx.MetroPreferredPE: ptr.To("pe-x")},
			},
			vm: vmmModels.NewVm(),
			wantAttrs: []string{
				vmCustomAttributePrefix4FailureDomain + metroSiteFailureDomainPrefix,
				vmCustomAttributePrefix4MetroPreferredPE + "pe-x",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setFailureDomainCustomAttributes(tt.rctx, tt.vm)

			if tt.vm == nil {
				return
			}
			if tt.wantAttrsEmpty {
				require.Empty(t, tt.vm.CustomAttributes)
				return
			}
			require.Equal(t, tt.wantAttrs, tt.vm.CustomAttributes)
		})
	}
}

func TestCheckFailureDomainStatus_MetroComparesSubnetNetworks(t *testing.T) {
	g := NewWithT(t)

	const (
		ns          = "default"
		metroName   = "metro-recovery"
		metroSite   = "metrosite-recovery"
		fd0Name     = "fd-site-01"
		fd1Name     = "fd-site-02"
		pe0UUID     = "00000000-0000-0000-0000-000000000010"
		pe1UUID     = "00000000-0000-0000-0000-000000000011"
		subnet0UUID = "00000000-0000-0000-0000-0000000000a1"
		subnet1UUID = "00000000-0000-0000-0000-0000000000a2"
	)

	scheme := runtime.NewScheme()
	g.Expect(infrav1.AddToScheme(scheme)).To(Succeed())
	g.Expect(capiv1beta2.AddToScheme(scheme)).To(Succeed())

	fd0 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd0Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{
				Type: infrav1.NutanixIdentifierUUID,
				UUID: ptr.To(pe0UUID),
			},
			Subnets: []infrav1.NutanixResourceIdentifier{
				{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(subnet0UUID)},
			},
		},
	}
	fd1 := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: fd1Name, Namespace: ns},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{
				Type: infrav1.NutanixIdentifierUUID,
				UUID: ptr.To(pe1UUID),
			},
			Subnets: []infrav1.NutanixResourceIdentifier{
				{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(subnet1UUID)},
			},
		},
	}
	metro := &infrav1.NutanixMetro{
		ObjectMeta: metav1.ObjectMeta{Name: metroName, Namespace: ns},
		Spec: infrav1.NutanixMetroSpec{
			FailureDomains: []corev1.LocalObjectReference{{Name: fd0Name}, {Name: fd1Name}},
		},
	}
	metrositeObj := &infrav1.NutanixMetroSite{
		ObjectMeta: metav1.ObjectMeta{Name: metroSite, Namespace: ns},
		Spec: infrav1.NutanixMetroSiteSpec{
			MetroRef:               corev1.LocalObjectReference{Name: metroName},
			PreferredFailureDomain: corev1.LocalObjectReference{Name: fd0Name},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(fd0, fd1, metro, metrositeObj).Build()
	reconciler := &NutanixMachineReconciler{Client: fakeClient}
	machineFD := metroSiteFailureDomainPrefix + metroSite
	vlan := subnetModels.SUBNETTYPE_VLAN

	newRecoveryMachine := func() *infrav1.NutanixMachine {
		return &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "nm-recovery",
				Namespace: ns,
				Labels: map[string]string{
					metroNativeFailureDomainLabelKey: fd0Name,
				},
				Annotations: map[string]string{
					metroActivePlacementPEAnnotation: fd1.Spec.PrismElementCluster.String(),
				},
			},
			Spec: infrav1.NutanixMachineSpec{
				Cluster: fd1.Spec.PrismElementCluster,
				Subnets: fd1.Spec.Subnets,
			},
		}
	}

	t.Run("accepts paired-site subnet when VLAN ID and CIDR match the native failure domain", func(t *testing.T) {
		g := NewWithT(t)
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockClusters.EXPECT().Get(gomock.Any(), pe0UUID).Return(
			&clustermgmtconfig.Cluster{ExtId: ptr.To(pe0UUID)}, nil)
		mockClient.MockClusters.EXPECT().Get(gomock.Any(), pe1UUID).Return(
			&clustermgmtconfig.Cluster{ExtId: ptr.To(pe1UUID)}, nil)
		mockClient.MockSubnets.EXPECT().Get(gomock.Any(), subnet0UUID).Return(&subnetModels.Subnet{
			ExtId: ptr.To(subnet0UUID), Name: ptr.To("Vlan-041-site-01"), SubnetType: &vlan, NetworkId: ptr.To(41), IpPrefix: ptr.To("10.0.0.0/24"),
		}, nil)
		mockClient.MockSubnets.EXPECT().Get(gomock.Any(), subnet1UUID).Return(&subnetModels.Subnet{
			ExtId: ptr.To(subnet1UUID), Name: ptr.To("Vlan-041-site-02"), SubnetType: &vlan, NetworkId: ptr.To(41), IpPrefix: ptr.To("10.0.0.0/24"),
		}, nil)

		ntnxMachine := newRecoveryMachine()
		mctx := &nctx.MachineContext{
			Context:         context.Background(),
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockClient.Client,
			Machine: &capiv1beta2.Machine{
				ObjectMeta: metav1.ObjectMeta{Name: "machine-recovery", Namespace: ns},
				Spec:       capiv1beta2.MachineSpec{FailureDomain: machineFD},
			},
		}

		err := reconciler.checkFailureDomainStatus(mctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(ntnxMachine.Status.FailureDomain).NotTo(BeNil())
		g.Expect(*ntnxMachine.Status.FailureDomain).To(Equal(machineFD))
	})

	t.Run("rejects paired-site subnet when VLAN ID differs from the native failure domain", func(t *testing.T) {
		g := NewWithT(t)
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockClient := NewMockConvergedClient(ctrl)
		mockClient.MockClusters.EXPECT().Get(gomock.Any(), pe0UUID).Return(
			&clustermgmtconfig.Cluster{ExtId: ptr.To(pe0UUID)}, nil)
		mockClient.MockClusters.EXPECT().Get(gomock.Any(), pe1UUID).Return(
			&clustermgmtconfig.Cluster{ExtId: ptr.To(pe1UUID)}, nil)
		mockClient.MockSubnets.EXPECT().Get(gomock.Any(), subnet0UUID).Return(&subnetModels.Subnet{
			ExtId: ptr.To(subnet0UUID), Name: ptr.To("Vlan-041-site-01"), SubnetType: &vlan, NetworkId: ptr.To(41), IpPrefix: ptr.To("10.0.0.0/24"),
		}, nil)
		mockClient.MockSubnets.EXPECT().Get(gomock.Any(), subnet1UUID).Return(&subnetModels.Subnet{
			ExtId: ptr.To(subnet1UUID), Name: ptr.To("Vlan-100-site-02"), SubnetType: &vlan, NetworkId: ptr.To(100), IpPrefix: ptr.To("10.0.1.0/24"),
		}, nil)

		ntnxMachine := newRecoveryMachine()
		mctx := &nctx.MachineContext{
			Context:         context.Background(),
			NutanixMachine:  ntnxMachine,
			ConvergedClient: mockClient.Client,
			Machine: &capiv1beta2.Machine{
				ObjectMeta: metav1.ObjectMeta{Name: "machine-recovery-mismatch", Namespace: ns},
				Spec:       capiv1beta2.MachineSpec{FailureDomain: machineFD},
			},
		}

		err := reconciler.checkFailureDomainStatus(mctx)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("not consistent with the referenced NutanixFailureDomain"))
		g.Expect(err.Error()).To(ContainSubstring("VLAN|100|10.0.1.0/24"))
		g.Expect(err.Error()).To(ContainSubstring("VLAN|41|10.0.0.0/24"))
	})
}

func Test_checkFailureDomainStatus_inheritsEmptyMachineSpec(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))

	peName := "vj-dh1-rutgear"
	subnetName := "nkp-dataplane-vlan"
	fd := &infrav1.NutanixFailureDomain{
		ObjectMeta: metav1.ObjectMeta{Name: "fd0", Namespace: "default"},
		Spec: infrav1.NutanixFailureDomainSpec{
			PrismElementCluster: infrav1.NutanixResourceIdentifier{
				Type: infrav1.NutanixIdentifierName,
				Name: &peName,
			},
			Subnets: []infrav1.NutanixResourceIdentifier{
				{Type: infrav1.NutanixIdentifierName, Name: &subnetName},
			},
		},
	}

	ntnxMachine := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-0", Namespace: "default"},
	}
	machine := &capiv1beta2.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-0", Namespace: "default"},
		Spec:       capiv1beta2.MachineSpec{FailureDomain: "fd0"},
	}

	reconciler := &NutanixMachineReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(fd).Build(),
	}
	mctx := &nctx.MachineContext{
		Context:        context.Background(),
		NutanixMachine: ntnxMachine,
		Machine:        machine,
	}

	require.NoError(t, reconciler.checkFailureDomainStatus(mctx))
	require.NotNil(t, ntnxMachine.Status.FailureDomain)
	require.Equal(t, "fd0", *ntnxMachine.Status.FailureDomain)
}

// findV1Beta1Condition returns the v1beta1 condition of the given type, or nil.
func findV1Beta1Condition(conds capiv1beta1.Conditions, t capiv1beta1.ConditionType) *capiv1beta1.Condition {
	for i := range conds {
		if conds[i].Type == t {
			return &conds[i]
		}
	}
	return nil
}

// findV1Beta2Condition returns the v1beta2 condition of the given type, or nil.
func findV1Beta2Condition(conds []metav1.Condition, t string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == t {
			return &conds[i]
		}
	}
	return nil
}

// conflictOnceClient wraps a client and injects a single Conflict error on the first
// status Patch call, so RetryOnConflict's re-fetch-and-retry path is exercised.
type conflictOnceClient struct {
	client.Client
	remaining *int
}

func (c *conflictOnceClient) Status() client.SubResourceWriter {
	return &conflictOnceStatusWriter{SubResourceWriter: c.Client.Status(), remaining: c.remaining}
}

type conflictOnceStatusWriter struct {
	client.SubResourceWriter
	remaining *int
}

func (w *conflictOnceStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if *w.remaining > 0 {
		*w.remaining--
		return apierrors.NewConflict(
			schema.GroupResource{Group: infrav1.GroupVersion.Group, Resource: "nutanixclusters"},
			obj.GetName(),
			errors.New("the object has been modified; please apply your changes to the latest version and try again"),
		)
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

func newClusterCategoryTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	require.NoError(t, capiv1beta2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func TestNutanixMachineReconciler_markClusterCategoryCreated(t *testing.T) {
	const clusterName = "test-cluster"
	const namespace = "default"

	t.Run("persists ClusterCategoryCreatedCondition=True and mirrors onto local copy", func(t *testing.T) {
		ctx := context.Background()
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
		}

		scheme := newClusterCategoryTestScheme(t)
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(ntnxCluster).
			WithStatusSubresource(ntnxCluster).
			Build()

		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixCluster: ntnxCluster}

		require.NoError(t, reconciler.markClusterCategoryCreated(rctx))

		// Durably persisted on the server.
		persisted := &infrav1.NutanixCluster{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(ntnxCluster), persisted))
		cond := findV1Beta1Condition(persisted.Status.Conditions, infrav1.ClusterCategoryCreatedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionTrue, cond.Status)

		require.NotNil(t, persisted.Status.V1Beta2)
		v2 := findV1Beta2Condition(persisted.Status.V1Beta2.Conditions, string(infrav1.ClusterCategoryCreatedCondition))
		require.NotNil(t, v2)
		assert.Equal(t, metav1.ConditionTrue, v2.Status)
		assert.Equal(t, infrav1.Succeeded, v2.Reason)

		// Mirrored onto the local copy so later calls in this reconcile short-circuit.
		local := findV1Beta1Condition(rctx.NutanixCluster.Status.Conditions, infrav1.ClusterCategoryCreatedCondition)
		require.NotNil(t, local)
		assert.Equal(t, corev1.ConditionTrue, local.Status)
	})

	t.Run("short-circuits on local True without touching the client", func(t *testing.T) {
		ctx := context.Background()
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
			Status: infrav1.NutanixClusterStatus{
				Conditions: capiv1beta1.Conditions{
					{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue},
				},
			},
		}

		scheme := newClusterCategoryTestScheme(t)
		// NutanixCluster is intentionally NOT registered in the client; any client
		// access would error, proving the early short-circuit avoids the client path.
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixCluster: ntnxCluster}

		require.NoError(t, reconciler.markClusterCategoryCreated(rctx))
	})

	t.Run("absorbs a transient conflict via the patch helper and persists the condition", func(t *testing.T) {
		ctx := context.Background()
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
		}

		scheme := newClusterCategoryTestScheme(t)
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(ntnxCluster).
			WithStatusSubresource(ntnxCluster).
			Build()

		// The CAPI patch helper runs its own optimistic-locked, conflict-retrying loop, so a
		// single injected conflict on the status Patch must be absorbed and retried internally.
		conflicts := 1
		reconciler := &NutanixMachineReconciler{Client: &conflictOnceClient{Client: fakeClient, remaining: &conflicts}}
		rctx := &nctx.MachineContext{Context: ctx, NutanixCluster: ntnxCluster}

		require.NoError(t, reconciler.markClusterCategoryCreated(rctx))
		assert.Equal(t, 0, conflicts, "the injected conflict should have been consumed by the patch helper's retry")

		persisted := &infrav1.NutanixCluster{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(ntnxCluster), persisted))
		cond := findV1Beta1Condition(persisted.Status.Conditions, infrav1.ClusterCategoryCreatedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionTrue, cond.Status)
	})
}

func TestNutanixMachineReconciler_markClusterCategoryCreationFailed(t *testing.T) {
	const clusterName = "test-cluster"
	const namespace = "default"

	t.Run("persists ClusterCategoryCreatedCondition=False with reason and message", func(t *testing.T) {
		ctx := context.Background()
		ntnxCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
		}

		scheme := newClusterCategoryTestScheme(t)
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(ntnxCluster).
			WithStatusSubresource(ntnxCluster).
			Build()

		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixCluster: ntnxCluster}

		cause := errors.New("boom")
		require.NoError(t, reconciler.markClusterCategoryCreationFailed(rctx, cause))

		persisted := &infrav1.NutanixCluster{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(ntnxCluster), persisted))
		cond := findV1Beta1Condition(persisted.Status.Conditions, infrav1.ClusterCategoryCreatedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionFalse, cond.Status)
		assert.Equal(t, infrav1.ClusterCategoryCreationFailed, cond.Reason)
		assert.Equal(t, capiv1beta1.ConditionSeverityError, cond.Severity)
		assert.Equal(t, cause.Error(), cond.Message)

		require.NotNil(t, persisted.Status.V1Beta2)
		v2 := findV1Beta2Condition(persisted.Status.V1Beta2.Conditions, string(infrav1.ClusterCategoryCreatedCondition))
		require.NotNil(t, v2)
		assert.Equal(t, metav1.ConditionFalse, v2.Status)
		assert.Equal(t, infrav1.ClusterCategoryCreationFailed, v2.Reason)
		assert.Equal(t, cause.Error(), v2.Message)
	})

	t.Run("does not downgrade when the server copy is already True", func(t *testing.T) {
		ctx := context.Background()
		// Local copy is stale (condition not set), so the early short-circuit does not
		// fire; the fresh server copy is already True and must not be downgraded.
		localCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
		}
		serverCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
			Status: infrav1.NutanixClusterStatus{
				Conditions: capiv1beta1.Conditions{
					{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue, Reason: infrav1.Succeeded},
				},
			},
		}

		scheme := newClusterCategoryTestScheme(t)
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(serverCluster).
			WithStatusSubresource(serverCluster).
			Build()

		reconciler := &NutanixMachineReconciler{Client: fakeClient}
		rctx := &nctx.MachineContext{Context: ctx, NutanixCluster: localCluster}

		require.NoError(t, reconciler.markClusterCategoryCreationFailed(rctx, errors.New("boom")))

		persisted := &infrav1.NutanixCluster{}
		require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(serverCluster), persisted))
		cond := findV1Beta1Condition(persisted.Status.Conditions, infrav1.ClusterCategoryCreatedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, corev1.ConditionTrue, cond.Status, "a transient machine failure must not downgrade a prior success")
	})

	t.Run("uses APIReader so a True seen only uncached skips the patch", func(t *testing.T) {
		ctx := context.Background()
		// Local copy is stale (condition not set), so the early short-circuit does not fire.
		localCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
		}
		// Cached client copy is also stale (condition not set) - if the skip decision read from
		// the cache it would patch to False.
		cachedCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
		}
		// APIReader copy is already True - the authoritative, uncached state.
		apiReaderCluster := &infrav1.NutanixCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
			Status: infrav1.NutanixClusterStatus{
				Conditions: capiv1beta1.Conditions{
					{Type: infrav1.ClusterCategoryCreatedCondition, Status: corev1.ConditionTrue, Reason: infrav1.Succeeded},
				},
			},
		}

		scheme := newClusterCategoryTestScheme(t)
		cachedClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(cachedCluster).
			WithStatusSubresource(cachedCluster).
			Build()
		apiReader := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(apiReaderCluster).
			WithStatusSubresource(apiReaderCluster).
			Build()

		reconciler := &NutanixMachineReconciler{Client: cachedClient, APIReader: apiReader}
		rctx := &nctx.MachineContext{Context: ctx, NutanixCluster: localCluster}

		require.NoError(t, reconciler.markClusterCategoryCreationFailed(rctx, errors.New("boom")))

		// Because the uncached read saw True, no patch was issued; the cached copy is untouched.
		persisted := &infrav1.NutanixCluster{}
		require.NoError(t, cachedClient.Get(ctx, client.ObjectKeyFromObject(cachedCluster), persisted))
		assert.Nil(t, findV1Beta1Condition(persisted.Status.Conditions, infrav1.ClusterCategoryCreatedCondition),
			"skip decision must come from the uncached APIReader, so no False condition should be written")
	})
}

func TestNutanixMachineReconciler_reconcileNormal_failedPendingCreateTask(t *testing.T) {
	const (
		vmName   = "test-vm"
		taskUUID = "create-task-uuid"
	)
	ctx := context.Background()

	newContext := func(mockConvergedClient *MockConvergedClientWrapper) *nctx.MachineContext {
		ntnxMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      vmName,
				Namespace: "default",
				Annotations: map[string]string{
					VMCreationTaskIDAnnotation:    taskUUID,
					VMCreationRequestIDAnnotation: "request-id",
				},
			},
			Spec: infrav1.NutanixMachineSpec{
				BootstrapRef: &corev1.ObjectReference{Kind: infrav1.NutanixMachineBootstrapRefKindSecret, Name: "bootstrap-secret", Namespace: "default"},
			},
		}
		cluster := &capiv1beta2.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
			Status: capiv1beta2.ClusterStatus{
				Initialization: capiv1beta2.ClusterInitializationStatus{InfrastructureProvisioned: ptr.To(true)},
			},
		}
		return &nctx.MachineContext{
			Context:         ctx,
			Cluster:         cluster,
			Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: "default"}},
			NutanixMachine:  ntnxMachine,
			NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ConvergedClient: mockConvergedClient.Client,
		}
	}

	setup := func(t *testing.T, ctrl *gomock.Controller) (*MockConvergedClientWrapper, *nctx.MachineContext, *NutanixMachineReconciler) {
		t.Helper()
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockDomainManager.EXPECT().GetPrismCentralVersion(ctx).Return("pc.7.5.0.5", nil)
		rctx := newContext(mockConvergedClient)
		return mockConvergedClient, rctx, &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, rctx.NutanixMachine)}
	}

	t.Run("keeps the task id when a lookup fails before the failure is classified", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient := NewMockConvergedClient(ctrl)
		mockConvergedClient.MockDomainManager.EXPECT().GetPrismCentralVersion(ctx).Return("", errors.New("prism unavailable"))
		rctx := newContext(mockConvergedClient)
		reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, rctx.NutanixMachine)}

		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:         ptr.To(taskUUID),
			Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
			ErrorMessages: []prismErrors.AppMessage{{Code: ptr.To("VMM-10000"), Message: ptr.To("internal error")}},
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Not(ctx), gomock.Any()).Return([]prismModels.Task{}, nil)

		_, err := reconciler.reconcileNormal(rctx)
		require.Error(t, err)
		assert.Equal(t, taskUUID, rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation])
		assert.Equal(t, "request-id", rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation])
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
	})

	t.Run("terminal child VMM-30102 sets failureReason without CreateAsync or backoff", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler := setup(t, ctrl)

		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:         ptr.To(taskUUID),
			Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
			ErrorMessages: []prismErrors.AppMessage{{Code: ptr.To("VMM-10011"), Message: ptr.To("retryable")}},
		}, nil)
		failedStatus := prismModels.TASKSTATUS_FAILED
		gomock.InOrder(
			mockConvergedClient.MockTasks.EXPECT().List(gomock.Not(ctx), gomock.Any()).Return([]prismModels.Task{{
				ExtId:                ptr.To("child-place-vm"),
				Status:               &failedStatus,
				OperationDescription: ptr.To("Place VM"),
				ErrorMessages:        []prismErrors.AppMessage{{Code: ptr.To("VMM-30102"), Message: ptr.To("invalid argument")}},
			}}, nil),
			mockConvergedClient.MockTasks.EXPECT().List(gomock.Not(ctx), gomock.Any()).Return([]prismModels.Task{}, nil),
		)
		// The failed task left a partial VM: its identity is recorded so delete can remove it.
		partial := vmmModels.NewVm()
		partial.Name = ptr.To(vmName)
		partial.ExtId = ptr.To("partial-vm-uuid")
		mockConvergedClient.MockVMs.EXPECT().List(ctx, FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{*partial}, nil)
		mockConvergedClient.MockVMs.EXPECT().Get(ctx, "partial-vm-uuid").Return(partial, nil)

		_, err := reconciler.reconcileNormal(rctx)
		require.Error(t, err)
		assert.ErrorContains(t, err, "invalid argument")
		require.NotNil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, createErrorFailureReason, *rctx.NutanixMachine.Status.FailureReason)
		assert.Equal(t, "partial-vm-uuid", rctx.NutanixMachine.Status.VmUUID)
		assert.Equal(t, GenerateProviderID("partial-vm-uuid"), rctx.NutanixMachine.Spec.ProviderID)
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreateFailureCountAnnotation])
		cond := v1beta1conditions.Get(rctx.NutanixMachine, infrav1.VMProvisionedCondition)
		require.NotNil(t, cond)
		assert.Equal(t, infrav1.VMProvisionedTaskFailed, cond.Reason)
	})

	t.Run("task-only VMM-10000 arms the sticky backoff without CreateAsync", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockConvergedClient, rctx, reconciler := setup(t, ctrl)

		mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
			ExtId:         ptr.To(taskUUID),
			Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
			ErrorMessages: []prismErrors.AppMessage{{Code: ptr.To("VMM-10000"), Message: ptr.To("internal error")}},
		}, nil)
		mockConvergedClient.MockTasks.EXPECT().List(gomock.Not(ctx), gomock.Any()).Return([]prismModels.Task{}, nil)
		// Post-failure lookup finds no VM.
		mockConvergedClient.MockVMs.EXPECT().List(ctx, FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{}, nil)

		result, err := reconciler.reconcileNormal(rctx)
		require.NoError(t, err)
		assert.Equal(t, failedVMCreateRetryAfter, result.RequeueAfter)
		assert.Nil(t, rctx.NutanixMachine.Status.FailureReason)
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation])
		assert.Empty(t, rctx.NutanixMachine.Annotations[VMCreationRequestIDAnnotation])
		assert.NotEmpty(t, rctx.NutanixMachine.Annotations[VMCreateRetryAfterAnnotation])
		assert.Equal(t, "1", rctx.NutanixMachine.Annotations[VMCreateFailureCountAnnotation])
	})
}

func TestNutanixMachineReconciler_getOrCreateVM_listedVMWithTerminalFailedTask(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx := context.Background()
	vmName := "test-vm"
	vmUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	taskUUID := "create-task-uuid"
	testProjectExtID := "test-project-ext-id"

	ntnxMachine := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-machine",
			Namespace:   "default",
			Annotations: map[string]string{VMCreationTaskIDAnnotation: taskUUID},
		},
		Spec: infrav1.NutanixMachineSpec{ProviderID: "nutanix://test-cluster-m1"},
	}

	listedVM := vmmModels.NewVm()
	listedVM.Name = ptr.To(vmName)
	listedVM.ExtId = ptr.To(vmUUID)
	listedVM.Project = vmmModels.NewProjectReference()
	listedVM.Project.ExtId = &testProjectExtID

	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockVMs.EXPECT().List(ctx, FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{*listedVM}, nil)
	mockConvergedClient.MockVMs.EXPECT().Get(ctx, vmUUID).Return(listedVM, nil)
	mockConvergedClient.MockTasks.EXPECT().Get(ctx, taskUUID).Return(&prismModels.Task{
		ExtId:         ptr.To(taskUUID),
		Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
		ErrorMessages: []prismErrors.AppMessage{{Code: ptr.To("VMM-30102"), Message: ptr.To("invalid argument")}},
	}, nil)
	mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return([]prismModels.Task{}, nil)

	rctx := &nctx.MachineContext{
		Context:         ctx,
		Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: vmName}},
		NutanixMachine:  ntnxMachine,
		NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
		ConvergedClient: mockConvergedClient.Client,
	}
	fakeClient := newGetOrCreateVMFakeClient(t, ntnxMachine)
	reconciler := &NutanixMachineReconciler{Client: fakeClient}

	vm, err := reconciler.getOrCreateVM(rctx, &nctx.ProjectInfo{ExtID: &testProjectExtID, Name: ptr.To("test-project")}, nil)
	require.Error(t, err)
	assert.Nil(t, vm)
	require.NotNil(t, ntnxMachine.Status.FailureReason)
	assert.Equal(t, createErrorFailureReason, *ntnxMachine.Status.FailureReason)
	// The listed VM is recorded so reconcileDelete removes it instead of skipping delete.
	assert.Equal(t, vmUUID, ntnxMachine.Status.VmUUID)
	assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), ntnxMachine.Spec.ProviderID)

	persisted := &infrav1.NutanixMachine{}
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(ntnxMachine), persisted))
	assert.Equal(t, vmUUID, persisted.Status.VmUUID)
	assert.Equal(t, fmt.Sprintf("nutanix://%s", vmUUID), persisted.Spec.ProviderID)
}

// ctxWithRequestID matches a context that went through v4Converged.WithRequestID. The header
// context key is unexported, so the marker is derived from a probe context, not hardcoded.
func ctxWithRequestID() gomock.Matcher {
	marker := strings.TrimPrefix(
		fmt.Sprint(v4Converged.WithRequestID(context.Background(), "probe")),
		fmt.Sprint(context.Background()),
	)
	return gomock.Cond(func(c context.Context) bool {
		return marker != "" && strings.Contains(fmt.Sprint(c), marker)
	})
}
