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
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	capxmetrics "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/metrics"
)

const (
	capxSystemNamespace = "capx-system"
	metricsE2ENamespace = "capx-metrics-e2e"
)

// SynchronizedBeforeSuite creates the kind management cluster and installs CAPX
// unless -e2e.use-existing-cluster=true. These specs only need that management
// cluster. They do not create a workload cluster on Prism Central.
var _ = Describe("CAPX infrastructure metrics", Label("metrics"), func() {
	var (
		ctx        context.Context
		restConfig *rest.Config
		clientset  *kubernetes.Clientset
		k8sClient  client.Client
		token      string
		localPort  uint16
		stopPF     chan struct{}
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		restConfig, err = clientcmd.BuildConfigFromFlags("", bootstrapClusterProxy.GetKubeconfigPath())
		Expect(err).NotTo(HaveOccurred())
		clientset, err = kubernetes.NewForConfig(restConfig)
		Expect(err).NotTo(HaveOccurred())
		k8sClient = bootstrapClusterProxy.GetClient()

		err = k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: metricsE2ENamespace},
		})
		Expect(err == nil || apierrors.IsAlreadyExists(err)).To(BeTrue(), "create metrics e2e namespace: %v", err)

		token = createMetricsReaderToken(ctx, clientset)
		stopPF = make(chan struct{})
		localPort = portForwardMetrics(ctx, clientset, restConfig, stopPF)
	})

	AfterEach(func() {
		if stopPF != nil {
			close(stopPF)
		}
		_ = k8sClient.DeleteAllOf(ctx, &infrav1.NutanixMachine{}, client.InNamespace(metricsE2ENamespace))
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: metricsE2ENamespace}})
	})

	It("serves scrape-time machine gauges without identifier labels", func() {
		body := scrapeMetrics(ctx, token, localPort)
		Expect(body).To(ContainSubstring("capx_infra_machines_ready"))
		Expect(body).To(ContainSubstring("capx_infra_machines_create_stuck"))
		Expect(body).NotTo(MatchRegexp(`(?i)(vm_uuid|task_uuid|failure_message)="[^"]+"`))
	})

	It("updates ready, failed, and stuck gauges from the informer cache", func() {
		baseline := scrapeMetrics(ctx, token, localPort)
		readyBefore := gaugeValue(baseline, "capx_infra_machines_ready", nil)
		stuckBefore := gaugeValue(baseline, "capx_infra_machines_create_stuck", nil)
		failedCreateBefore := gaugeValue(baseline, "capx_infra_machines_failed", map[string]string{"failure_reason": "CreateError"})

		readyMachine := newMetricsTestMachine("metrics-ready")
		Expect(k8sClient.Create(ctx, readyMachine)).To(Succeed())
		readyMachine.Status.Ready = true
		Expect(k8sClient.Status().Update(ctx, readyMachine)).To(Succeed())

		failedMachine := newMetricsTestMachine("metrics-failed")
		Expect(k8sClient.Create(ctx, failedMachine)).To(Succeed())
		failedMachine.Status.FailureReason = ptr.To("CreateError")
		failedMachine.Status.FailureMessage = ptr.To("forced for metrics e2e")
		Expect(k8sClient.Status().Update(ctx, failedMachine)).To(Succeed())

		stuckMachine := newMetricsTestMachine("metrics-stuck")
		stuckMachine.Annotations = map[string]string{
			capxmetrics.VMCreateStartedAtAnnotation: time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339),
		}
		Expect(k8sClient.Create(ctx, stuckMachine)).To(Succeed())

		Eventually(func(g Gomega) {
			body := scrapeMetrics(ctx, token, localPort)
			g.Expect(gaugeValue(body, "capx_infra_machines_ready", nil)).To(BeNumerically(">=", readyBefore+1))
			g.Expect(gaugeValue(body, "capx_infra_machines_create_stuck", nil)).To(BeNumerically(">=", stuckBefore+1))
			g.Expect(gaugeValue(body, "capx_infra_machines_failed", map[string]string{"failure_reason": "CreateError"})).
				To(BeNumerically(">=", failedCreateBefore+1))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})
})

func newMetricsTestMachine(name string) *infrav1.NutanixMachine {
	// No CAPI Machine owner: the reconciler waits for OwnerRef and does not call Prism.
	return &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: metricsE2ENamespace,
		},
		Spec: infrav1.NutanixMachineSpec{
			VCPUSockets:    1,
			VCPUsPerSocket: 1,
			MemorySize:     resource.MustParse("2Gi"),
			SystemDiskSize: resource.MustParse("20Gi"),
			Cluster: infrav1.NutanixResourceIdentifier{
				Type: infrav1.NutanixIdentifierName,
				Name: ptr.To("metrics-e2e-unused-pe"),
			},
			Subnets: []infrav1.NutanixResourceIdentifier{{
				Type: infrav1.NutanixIdentifierName,
				Name: ptr.To("metrics-e2e-unused-subnet"),
			}},
			Image: &infrav1.NutanixResourceIdentifier{
				Type: infrav1.NutanixIdentifierName,
				Name: ptr.To("metrics-e2e-unused-image"),
			},
		},
	}
}

func createMetricsReaderToken(ctx context.Context, clientset *kubernetes.Clientset) string {
	const saName = "capx-metrics-e2e"
	_, err := clientset.CoreV1().ServiceAccounts(capxSystemNamespace).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: capxSystemNamespace},
	}, metav1.CreateOptions{})
	if err != nil {
		Expect(err.Error()).To(ContainSubstring("already exists"))
	}
	_, err = clientset.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "capx-metrics-e2e"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "capx-metrics-reader"},
		Subjects: []rbacv1.Subject{{
			Kind: "ServiceAccount", Name: saName, Namespace: capxSystemNamespace,
		}},
	}, metav1.CreateOptions{})
	if err != nil {
		Expect(err.Error()).To(ContainSubstring("already exists"))
	}
	DeferCleanup(func() {
		_ = clientset.RbacV1().ClusterRoleBindings().Delete(context.Background(), "capx-metrics-e2e", metav1.DeleteOptions{})
		_ = clientset.CoreV1().ServiceAccounts(capxSystemNamespace).Delete(context.Background(), saName, metav1.DeleteOptions{})
	})

	token, err := clientset.CoreV1().ServiceAccounts(capxSystemNamespace).CreateToken(ctx, saName, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: int64Ptr(600)},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	return token.Status.Token
}

func portForwardMetrics(ctx context.Context, clientset *kubernetes.Clientset, restConfig *rest.Config, stop chan struct{}) uint16 {
	var pods corev1.PodList
	Expect(bootstrapClusterProxy.GetClient().List(ctx, &pods,
		client.InNamespace(capxSystemNamespace),
		client.MatchingLabels{"control-plane": "controller-manager"},
	)).To(Succeed())
	var podName string
	for i := range pods.Items {
		if pods.Items[i].Status.Phase == corev1.PodRunning {
			podName = pods.Items[i].Name
			break
		}
	}
	Expect(podName).NotTo(BeEmpty(), "CAPX controller pod must be running on the management cluster")

	ready := make(chan struct{})
	transport, upgrader, err := spdy.RoundTripperFor(restConfig)
	Expect(err).NotTo(HaveOccurred())
	req := clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(capxSystemNamespace).
		Name(podName).
		SubResource("portforward")
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, req.URL())
	forwarder, err := portforward.New(dialer, []string{"0:8443"}, stop, ready, GinkgoWriter, GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	go func() {
		defer GinkgoRecover()
		Expect(forwarder.ForwardPorts()).To(Succeed())
	}()
	Eventually(ready, time.Minute, time.Second).Should(BeClosed())
	ports, err := forwarder.GetPorts()
	Expect(err).NotTo(HaveOccurred())
	Expect(ports).NotTo(BeEmpty())
	return ports[0].Local
}

func scrapeMetrics(ctx context.Context, token string, localPort uint16) string {
	httpClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // e2e uses the controller's generated certificate
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://127.0.0.1:%d/metrics", localPort), nil)
	Expect(err).NotTo(HaveOccurred())
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := httpClient.Do(request)
	Expect(err).NotTo(HaveOccurred())
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(response.StatusCode).To(Equal(http.StatusOK), string(body))
	return string(body)
}

func gaugeValue(body, name string, labels map[string]string) float64 {
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, name) || strings.HasPrefix(line, "#") {
			continue
		}
		metric, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if !metricLabelsMatch(metric, name, labels) {
			continue
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		Expect(err).NotTo(HaveOccurred())
		return parsed
	}
	return 0
}

func metricLabelsMatch(metric, name string, want map[string]string) bool {
	if len(want) == 0 {
		return metric == name || strings.HasPrefix(metric, name+"{")
	}
	if !strings.HasPrefix(metric, name+"{") {
		return false
	}
	for key, value := range want {
		pattern := regexp.MustCompile(fmt.Sprintf(`%s="%s"`, regexp.QuoteMeta(key), regexp.QuoteMeta(value)))
		if !pattern.MatchString(metric) {
			return false
		}
	}
	return true
}

func int64Ptr(v int64) *int64 { return &v }
