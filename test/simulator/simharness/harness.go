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

// Package simharness holds shared bootstrap helpers for simrun and simcampaign.
package simharness

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

// FreePort binds 127.0.0.1:0 and returns an unused TCP port.
func FreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// WaitHTTP polls url until it returns 200 or ctx is done.
// For https URLs, caPEMPath must point at a PEM CA that signs the server cert.
func WaitHTTP(ctx context.Context, url string, caPEMPath ...string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	if strings.HasPrefix(url, "https://") {
		if len(caPEMPath) == 0 || caPEMPath[0] == "" {
			return fmt.Errorf("https WaitHTTP requires a CA PEM path")
		}
		pem, err := os.ReadFile(caPEMPath[0])
		if err != nil {
			return fmt.Errorf("reading CA %s: %w", caPEMPath[0], err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return fmt.Errorf("no certificates found in %s", caPEMPath[0])
		}
		client.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		}
	}
	for {
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s never became healthy: %v", url, err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// CapiCRDDir locates the CAPI core CRDs inside the module cache.
func CapiCRDDir(repoRoot string) (string, error) {
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/cluster-api")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("locating sigs.k8s.io/cluster-api module: %w", err)
	}
	dir := string(bytes.TrimSpace(out))
	candidates := []string{
		filepath.Join(dir, "core", "config", "crd", "bases"),
		filepath.Join(dir, "config", "crd", "bases"),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("CAPI CRD bases not found under %s", dir)
}

// StartEnvtest starts kube-apiserver and etcd with CAPI and CAPX CRDs.
func StartEnvtest(repoRoot, assets string) (*rest.Config, *envtest.Environment, error) {
	capiCRDs, err := CapiCRDDir(repoRoot)
	if err != nil {
		return nil, nil, err
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(repoRoot, "config/crd/bases"), capiCRDs},
		BinaryAssetsDirectory: assets,
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		return nil, nil, fmt.Errorf("starting envtest: %w", err)
	}
	if err := LabelCAPXCRDs(cfg); err != nil {
		_ = env.Stop()
		return nil, nil, err
	}
	return cfg, env, nil
}

// LabelCAPXCRDs stamps the CAPI contract-version label on CAPX CRDs.
func LabelCAPXCRDs(cfg *rest.Config) error {
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		return err
	}
	ctx := context.Background()
	crds := &apiextensionsv1.CustomResourceDefinitionList{}
	if err := c.List(ctx, crds); err != nil {
		return err
	}
	for i := range crds.Items {
		crd := &crds.Items[i]
		if crd.Spec.Group != infrav1.GroupVersion.Group {
			continue
		}
		if crd.Labels == nil {
			crd.Labels = map[string]string{}
		}
		crd.Labels["cluster.x-k8s.io/v1beta1"] = "v1beta1"
		if err := c.Update(ctx, crd); err != nil {
			return fmt.Errorf("labelling CRD %s: %w", crd.Name, err)
		}
	}
	return nil
}

// WriteKubeconfig writes an envtest kubeconfig to path.
func WriteKubeconfig(cfg *rest.Config, path string) error {
	kc := clientcmdapi.NewConfig()
	kc.Clusters["envtest"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kc.AuthInfos["envtest"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData, Token: cfg.BearerToken,
	}
	kc.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "envtest"}
	kc.CurrentContext = "envtest"
	return clientcmd.WriteToFile(*kc, path)
}

// Proc is a tracked subprocess with an owned log file.
type Proc struct {
	Name string
	Cmd  *exec.Cmd
	Log  *os.File
}

// StartProc starts bin with args, logging to workdir/name.log (append).
func StartProc(name, workdir string, env []string, bin string, args ...string) (*Proc, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), env...)
	logf, err := os.OpenFile(filepath.Join(workdir, name+".log"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Dir = workdir
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return nil, fmt.Errorf("starting %s: %w", name, err)
	}
	fmt.Printf("started %s (pid %d)\n", name, cmd.Process.Pid)
	return &Proc{Name: name, Cmd: cmd, Log: logf}, nil
}

// Stop sends Interrupt then Kill, waits, and closes the log file.
func (p *Proc) Stop() {
	if p == nil || p.Cmd == nil || p.Cmd.Process == nil {
		return
	}
	_ = p.Cmd.Process.Signal(os.Interrupt)
	done := make(chan struct{})
	go func() { _ = p.Cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		_ = p.Cmd.Process.Kill()
		<-done
	}
	if p.Log != nil {
		_ = p.Log.Close()
		p.Log = nil
	}
}
