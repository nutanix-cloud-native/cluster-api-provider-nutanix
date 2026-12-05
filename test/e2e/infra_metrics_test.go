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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const capxSystemNamespace = "capx-system"

// This spec checks the live metrics endpoint on the management cluster.
// Gauge values for stuck, failed, and ready machines are covered by the
// collector unit tests. Those do not need a Prism Central.
var _ = Describe("CAPX infrastructure metrics", Label("metrics"), func() {
	It("serves scrape-time machine gauges to a metrics reader", func() {
		ctx := context.Background()
		restConfig, err := clientcmd.BuildConfigFromFlags("", bootstrapClusterProxy.GetKubeconfigPath())
		Expect(err).NotTo(HaveOccurred())
		clientset, err := kubernetes.NewForConfig(restConfig)
		Expect(err).NotTo(HaveOccurred())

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
		Expect(podName).NotTo(BeEmpty())

		const saName = "capx-metrics-e2e"
		_, err = clientset.CoreV1().ServiceAccounts(capxSystemNamespace).Create(ctx, &corev1.ServiceAccount{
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

		stop := make(chan struct{})
		defer close(stop)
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

		httpClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // the e2e cluster uses the controller's generated certificate
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://127.0.0.1:%d/metrics", ports[0].Local), nil)
		Expect(err).NotTo(HaveOccurred())
		request.Header.Set("Authorization", "Bearer "+token.Status.Token)
		response, err := httpClient.Do(request)
		Expect(err).NotTo(HaveOccurred())
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(response.StatusCode).To(Equal(http.StatusOK), string(body))
		text := string(body)
		Expect(text).To(ContainSubstring("capx_infra_machines_ready"))
		Expect(text).To(ContainSubstring("capx_infra_machines_create_stuck"))
		Expect(strings.Contains(text, "vm_uuid") || strings.Contains(text, "task_uuid")).To(BeFalse())
	})
})

func int64Ptr(v int64) *int64 { return &v }
