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
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/failurepropagation"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

const missingFailurePropagationImage = "capx-missing-image-failure-propagation"

// The cluster template MHC uses a 10 minute nodeStartupTimeout. This spec
// shortens that value so Machine Health Check actually deletes the machine
// during the test. The failure annotation does not depend on the timeout.
const failurePropagationNodeStartupTimeout = "1m0s"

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
		// The default template shares one NutanixMachineTemplate between the
		// control plane and the workers. Only the worker copy gets the missing
		// image, so the control plane can still initialize.
		var err error
		rendered, err = workerOnlyMissingImage(rendered, clusterName, missingFailurePropagationImage)
		Expect(err).NotTo(HaveOccurred())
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
		By("waiting for CAPX to set the worker NutanixMachine failure status")
		Eventually(func(g Gomega) {
			list := &infrav1.NutanixMachineList{}
			g.Expect(c.List(ctx, list, client.InNamespace(namespace.Name))).To(Succeed())
			for i := range list.Items {
				if list.Items[i].Labels[capiv1beta2.MachineDeploymentNameLabel] == "" {
					continue
				}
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
		workerDeployment := failed.Labels[capiv1beta2.MachineDeploymentNameLabel]
		Expect(workerDeployment).NotTo(BeEmpty())

		By("waiting for the worker MachineDeployment annotation to copy that error without clearing the machine status")
		var record failurepropagation.FailureRecord
		Eventually(func(g Gomega) {
			for _, candidate := range machineDeploymentRecords(g, c, namespace.Name, workerDeployment) {
				if candidate.Spec.NutanixMachineRef.UID == failed.UID {
					record = candidate
					return
				}
			}
			g.Expect(record.Spec.NutanixMachineRef.Name).NotTo(BeEmpty())
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
		for _, candidate := range clusterFailureRecords(Default, c, namespace.Name, clusterName) {
			Expect(candidate.Spec.NutanixMachineRef.UID).NotTo(Equal(failed.UID))
		}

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

		By("confirming the worker MachineDeployment annotation still has the image error")
		var preserved failurepropagation.FailureRecord
		Eventually(func(g Gomega) {
			preserved = failurepropagation.FailureRecord{}
			for _, candidate := range machineDeploymentRecords(g, c, namespace.Name, workerDeployment) {
				if candidate.Spec.NutanixMachineRef.UID == failed.UID {
					preserved = candidate
					break
				}
			}
			g.Expect(preserved.Spec.NutanixMachineRef.UID).To(Equal(failed.UID))
			g.Expect(preserved.Status.MachineDeleted).To(BeTrue())
			g.Expect(preserved.Status.FailurePresentAtDeletion).To(BeTrue())
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
		Expect(preserved.Status.MachineDeleted).To(BeTrue())
		Expect(preserved.Status.FailurePresentAtDeletion).To(BeTrue())
		Expect(preserved.Status.FailureMessage).To(Equal(record.Status.FailureMessage))
		Expect(preserved.Status.FailedResources).To(ContainElement(failurepropagation.FailureResourceImage))
		Expect(preserved.Status.ResourceContext.Image).NotTo(BeNil())
		Expect(preserved.Status.ResourceContext.Image.Name).To(Equal(missingFailurePropagationImage))
	})
})

func workerOnlyMissingImage(rendered, clusterName, missingImage string) (string, error) {
	workerTemplate := clusterName + "-mt-workers"
	sharedTemplate := clusterName + "-mt-0"
	docs := strings.Split(rendered, "\n---\n")
	out := make([]string, 0, len(docs)+1)
	var workerCopy string
	rewroteDeployment := false
	for _, doc := range docs {
		trimmed := strings.TrimSpace(doc)
		if trimmed == "" {
			continue
		}
		rewritten, copied, changed, err := rewriteWorkerImageDoc(trimmed, sharedTemplate, workerTemplate, missingImage)
		if err != nil {
			return "", err
		}
		out = append(out, rewritten)
		if copied != "" {
			workerCopy = copied
		}
		rewroteDeployment = rewroteDeployment || changed
	}
	if workerCopy == "" || !rewroteDeployment {
		return "", fmt.Errorf("cluster template did not contain worker template %s and a MachineDeployment that uses it", sharedTemplate)
	}
	out = append(out, strings.TrimSpace(workerCopy))
	return strings.Join(out, "\n---\n") + "\n", nil
}

func rewriteWorkerImageDoc(trimmed, sharedTemplate, workerTemplate, missingImage string) (string, string, bool, error) {
	obj := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(trimmed), &obj); err != nil || obj["kind"] == nil {
		return trimmed, "", false, nil
	}
	kind, _ := obj["kind"].(string)
	meta, _ := obj["metadata"].(map[string]interface{})
	name, _ := meta["name"].(string)
	if kind == "NutanixMachineTemplate" && name == sharedTemplate {
		copied, err := cloneWorkerTemplate(obj, sharedTemplate, workerTemplate, missingImage)
		return trimmed, copied, false, err
	}
	if kind == "MachineDeployment" {
		return retargetWorkerDeployment(trimmed, obj, sharedTemplate, workerTemplate)
	}
	return trimmed, "", false, nil
}

func cloneWorkerTemplate(obj map[string]interface{}, sharedTemplate, workerTemplate, missingImage string) (string, error) {
	raw, err := yaml.Marshal(obj)
	if err != nil {
		return "", err
	}
	clone := map[string]interface{}{}
	if err := yaml.Unmarshal(raw, &clone); err != nil {
		return "", err
	}
	cloneMeta, _ := clone["metadata"].(map[string]interface{})
	if cloneMeta == nil {
		return "", fmt.Errorf("worker template %s has no metadata", sharedTemplate)
	}
	cloneMeta["name"] = workerTemplate
	if err := unstructured.SetNestedField(clone, missingImage, "spec", "template", "spec", "image", "name"); err != nil {
		return "", err
	}
	copied, err := yaml.Marshal(clone)
	if err != nil {
		return "", err
	}
	return string(copied), nil
}

func retargetWorkerDeployment(trimmed string, obj map[string]interface{}, sharedTemplate, workerTemplate string) (string, string, bool, error) {
	refName, _, _ := unstructured.NestedString(obj, "spec", "template", "spec", "infrastructureRef", "name")
	if refName != sharedTemplate {
		return trimmed, "", false, nil
	}
	if err := unstructured.SetNestedField(obj, workerTemplate, "spec", "template", "spec", "infrastructureRef", "name"); err != nil {
		return "", "", false, err
	}
	rewritten, err := yaml.Marshal(obj)
	if err != nil {
		return "", "", false, err
	}
	return strings.TrimSpace(string(rewritten)), "", true, nil
}

func machineDeploymentRecords(g Gomega, c client.Client, namespace, name string) []failurepropagation.FailureRecord {
	md := &capiv1beta2.MachineDeployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, md)).To(Succeed())
	g.Expect(md.Spec.ClusterName).NotTo(BeEmpty())
	return decodeFailureAnnotation(md.Annotations)
}

func clusterFailureRecords(g Gomega, c client.Client, namespace, name string) []failurepropagation.FailureRecord {
	cluster := &capiv1beta2.Cluster{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cluster)).To(Succeed())
	return decodeFailureAnnotation(cluster.Annotations)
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
