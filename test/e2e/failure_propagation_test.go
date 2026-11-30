//go:build e2e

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

package e2e

import (
	"encoding/json"
	"regexp"
	"time"

	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/failurepropagation"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

const missingFailurePropagationImage = "capx-missing-image-failure-propagation"

// The cluster template MHC uses a 10 minute nodeStartupTimeout. This spec
// shortens that value so Machine Health Check actually deletes the machine
// during the test. The failure annotation does not depend on the timeout.
const failurePropagationNodeStartupTimeout = "1m0s"

var kubeadmControlPlaneListGVK = schema.GroupVersionKind{
	Group: "controlplane.cluster.x-k8s.io", Version: "v1beta2", Kind: "KubeadmControlPlaneList",
}

var _ = Describe("NutanixMachine failure propagation", Label("failure-propagation"), func() {
	const specName = "failure-propagation"

	var (
		namespace        *corev1.Namespace
		clusterName      string
		clusterResources *clusterctl.ApplyClusterTemplateAndWaitResult
		cancelWatches    func()
		testHelper       testHelperInterface
	)

	BeforeEach(func() {
		testHelper = newTestHelper(e2eConfig)
		clusterName = testHelper.generateTestClusterName(specName)
		clusterResources = new(clusterctl.ApplyClusterTemplateAndWaitResult)
		Expect(bootstrapClusterProxy).NotTo(BeNil(), "BootstrapClusterProxy can't be nil")
		namespace, cancelWatches = setupSpecNamespace(ctx, specName, bootstrapClusterProxy, artifactFolder)
	})

	AfterEach(func() {
		dumpSpecResourcesAndCleanup(ctx, specName, bootstrapClusterProxy, artifactFolder, namespace, cancelWatches, clusterResources.Cluster, e2eConfig.GetIntervals, skipCleanup)
	})

	It("keeps the image error on the parent after Machine Health Check deletes the NutanixMachine", func() {
		By("applying a cluster whose machine image does not exist")
		template := clusterctl.ConfigCluster(ctx, clusterctl.ConfigClusterInput{
			LogFolder:                artifactFolder,
			ClusterctlConfigPath:     clusterctlConfigPath,
			KubeconfigPath:           bootstrapClusterProxy.GetKubeconfigPath(),
			InfrastructureProvider:   clusterctl.DefaultInfrastructureProvider,
			Flavor:                   clusterctl.DefaultFlavor,
			Namespace:                namespace.Name,
			ClusterName:              clusterName,
			KubernetesVersion:        e2eConfig.MustGetVariable(KubernetesVersion),
			ControlPlaneMachineCount: ptr.To(int64(1)),
			WorkerMachineCount:       ptr.To(int64(1)),
		})
		Expect(template).NotTo(BeNil())
		rendered := string(template)
		rendered = regexp.MustCompile(`(?m)(image:\n\s+name: )\S+`).ReplaceAllString(rendered, "${1}"+missingFailurePropagationImage)
		rendered = regexp.MustCompile(`nodeStartupTimeout: \S+`).ReplaceAllString(rendered, "nodeStartupTimeout: "+failurePropagationNodeStartupTimeout)
		Expect(rendered).To(ContainSubstring(missingFailurePropagationImage))
		Expect(rendered).To(ContainSubstring("nodeStartupTimeout: " + failurePropagationNodeStartupTimeout))
		Expect(bootstrapClusterProxy.CreateOrUpdate(ctx, []byte(rendered))).To(Succeed())

		clusterResources.Cluster = framework.GetClusterByName(ctx, framework.GetClusterByNameInput{
			Getter:    bootstrapClusterProxy.GetClient(),
			Name:      clusterName,
			Namespace: namespace.Name,
		})
		Expect(clusterResources.Cluster).NotTo(BeNil())

		c := bootstrapClusterProxy.GetClient()
		var failed infrav1.NutanixMachine
		By("waiting for CAPX to set the existing NutanixMachine failure status")
		Eventually(func(g Gomega) {
			list := &infrav1.NutanixMachineList{}
			g.Expect(c.List(ctx, list, client.InNamespace(namespace.Name))).To(Succeed())
			for i := range list.Items {
				message := ""
				if list.Items[i].Status.FailureMessage != nil {
					message = *list.Items[i].Status.FailureMessage
				}
				if list.Items[i].Status.FailureReason != nil && *list.Items[i].Status.FailureReason == "CreateError" {
					g.Expect(message).To(ContainSubstring("image"))
					failed = list.Items[i]
					return
				}
			}
			g.Expect(failed.Name).NotTo(BeEmpty())
		}).WithTimeout(8 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		By("waiting for the parent annotation to copy that error without clearing the machine status")
		var record failurepropagation.FailureRecord
		Eventually(func(g Gomega) {
			for _, candidate := range failureAnnotations(g, c, namespace.Name) {
				if candidate.Spec.NutanixMachineRef.UID == failed.UID {
					record = candidate
					return
				}
			}
			g.Expect(record.Spec.NutanixMachineRef.Name).NotTo(BeEmpty())
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

		Expect(record.Status.FailureMessage).To(ContainSubstring(missingFailurePropagationImage))
		Expect(record.Status.FailedResources).To(ContainElement(failurepropagation.FailureResourceImage))
		Expect(record.Status.MachineFailureReason).To(Equal("CreateError"))
		Expect(record.Status.MachineDeleted).To(BeFalse())
		Expect(record.Spec.ClusterName).To(Equal(clusterName))

		stillThere := &infrav1.NutanixMachine{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(&failed), stillThere)).To(Succeed())
		Expect(stillThere.Status.FailureReason).NotTo(BeNil())
		Expect(*stillThere.Status.FailureReason).To(Equal("CreateError"))
		Expect(stillThere.Status.FailureMessage).NotTo(BeNil())
		Expect(*stillThere.Status.FailureMessage).To(ContainSubstring(missingFailurePropagationImage))

		By("waiting for Machine Health Check to delete the machine")
		Eventually(func(g Gomega) {
			current := &infrav1.NutanixMachine{}
			err := c.Get(ctx, client.ObjectKeyFromObject(&failed), current)
			g.Expect(client.IgnoreNotFound(err)).To(Succeed())
			g.Expect(err).To(HaveOccurred(), "NutanixMachine %s is still present", failed.Name)
		}).WithTimeout(8 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		By("confirming the parent annotation still has the image error")
		var preserved failurepropagation.FailureRecord
		for _, candidate := range failureAnnotations(Default, c, namespace.Name) {
			if candidate.Spec.NutanixMachineRef.UID == failed.UID {
				preserved = candidate
				break
			}
		}
		Expect(preserved.Spec.NutanixMachineRef.UID).To(Equal(failed.UID))
		Expect(preserved.Status.MachineDeleted).To(BeTrue())
		Expect(preserved.Status.FailurePresentAtDeletion).To(BeTrue())
		Expect(preserved.Status.FailureMessage).To(Equal(record.Status.FailureMessage))
		Expect(preserved.Status.FailedResources).To(ContainElement(failurepropagation.FailureResourceImage))
		Expect(preserved.Status.ResourceContext.Image).NotTo(BeNil())
		Expect(preserved.Status.ResourceContext.Image.Name).To(Equal(missingFailurePropagationImage))
	})
})

func failureAnnotations(g Gomega, c client.Client, namespace string) []failurepropagation.FailureRecord {
	var records []failurepropagation.FailureRecord
	mdList := &capiv1beta2.MachineDeploymentList{}
	g.Expect(c.List(ctx, mdList, client.InNamespace(namespace))).To(Succeed())
	for i := range mdList.Items {
		records = append(records, decodeFailureAnnotation(mdList.Items[i].Annotations)...)
	}

	clusterList := &capiv1beta2.ClusterList{}
	g.Expect(c.List(ctx, clusterList, client.InNamespace(namespace))).To(Succeed())
	for i := range clusterList.Items {
		records = append(records, decodeFailureAnnotation(clusterList.Items[i].Annotations)...)
	}

	kcpList := &unstructured.UnstructuredList{}
	kcpList.SetGroupVersionKind(kubeadmControlPlaneListGVK)
	g.Expect(c.List(ctx, kcpList, client.InNamespace(namespace))).To(Succeed())
	for i := range kcpList.Items {
		records = append(records, decodeFailureAnnotation(kcpList.Items[i].GetAnnotations())...)
	}
	return records
}

func decodeFailureAnnotation(annotations map[string]string) []failurepropagation.FailureRecord {
	raw := annotations[failurepropagation.AnnotationKey]
	if raw == "" {
		return nil
	}
	var doc failurepropagation.FailureDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil
	}
	return doc.Records
}
