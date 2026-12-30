/*
Copyright 2024 The Kubernetes Authors.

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

package clustercache

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/kubeconfig"
	"sigs.k8s.io/cluster-api/util/secret"
)

func TestCreateConnectionCredentialSource(t *testing.T) {
	localCluster := client.ObjectKey{Namespace: "openshift-cluster-api", Name: "local"}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("projected-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name        string
		cluster     client.ObjectKey
		configured  *client.ObjectKey
		selfManaged bool
	}{
		{name: "exact match", cluster: localCluster, configured: &localCluster, selfManaged: true},
		{name: "different name", cluster: client.ObjectKey{Namespace: localCluster.Namespace, Name: "hosted"}, configured: &localCluster},
		{name: "different namespace", cluster: client.ObjectKey{Namespace: "clusters", Name: localCluster.Name}, configured: &localCluster},
		{name: "no local cluster configured", cluster: localCluster},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			options := Options{Client: ClientOptions{UserAgent: "clustercache-test", Timeout: 10 * time.Second, QPS: 20, Burst: 30}}
			if !tt.selfManaged {
				// Model a hosted control plane with a separate endpoint and inline credentials.
				cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: tt.cluster.Name, Namespace: tt.cluster.Namespace}}
				options.SecretClient = fake.NewClientBuilder().WithObjects(kubeconfig.GenerateSecret(cluster, kubeconfig.FromEnvTestConfig(env.Config, cluster))).Build()
			}
			config := buildClusterAccessorConfig(env.GetScheme(), options, nil)
			config.SelfManagedCluster = tt.configured
			accessor := newClusterAccessor(ctx, tt.cluster, config)
			connection, err := accessor.createConnection(ctx, func() (*rest.Config, error) {
				g.Expect(tt.selfManaged).To(BeTrue(), "in-cluster credentials must only be loaded for the configured Cluster")
				config := rest.CopyConfig(env.Config)
				config.BearerTokenFile = tokenFile
				return config, nil
			})
			g.Expect(err).ToNot(HaveOccurred())
			defer connection.Cache.Stop()
			g.Expect(connection.RESTConfig.Host).To(Equal(env.Config.Host))
			g.Expect(connection.RESTConfig.UserAgent).To(Equal(options.Client.UserAgent))
			g.Expect(connection.RESTConfig.Timeout).To(Equal(options.Client.Timeout))
			g.Expect(connection.RESTConfig.QPS).To(Equal(options.Client.QPS))
			g.Expect(connection.RESTConfig.Burst).To(Equal(options.Client.Burst))
			if tt.selfManaged {
				// SecretClient is nil, so fetching a Secret would fail this test.
				g.Expect(connection.RESTConfig.BearerTokenFile).To(Equal(tokenFile))
			} else {
				g.Expect(connection.RESTConfig.BearerTokenFile).To(BeEmpty())
				g.Expect(connection.RESTConfig.CAData).To(Equal(env.Config.CAData))
				g.Expect(connection.RESTConfig.CertData).To(Equal(env.Config.CertData))
				g.Expect(connection.RESTConfig.KeyData).To(Equal(env.Config.KeyData))
			}
		})
	}
}

func TestConnectInClusterConfigFailure(t *testing.T) {
	g := NewWithT(t)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	cluster := client.ObjectKey{Namespace: "openshift-cluster-api", Name: "local"}
	accessor := newClusterAccessor(ctx, cluster, &clusterAccessorConfig{SelfManagedCluster: &cluster})
	g.Expect(accessor.Connect(ctx)).To(MatchError(rest.ErrNotInCluster))
	g.Expect(accessor.Connected(ctx)).To(BeFalse())
	g.Expect(accessor.lockedState.lastConnectionCreationErrorTime.IsZero()).To(BeFalse())
}

func TestRunningOnWorkloadCluster(t *testing.T) {
	tests := []struct {
		name                      string
		currentControllerMetadata *metav1.ObjectMeta
		clusterObjects            []client.Object
		expected                  bool
	}{
		{
			name: "should return true if the controller is running on the workload cluster",
			currentControllerMetadata: &metav1.ObjectMeta{
				Name:      "controller-pod",
				Namespace: "controller-pod-namespace",
				UID:       types.UID("controller-pod-uid"),
			},
			clusterObjects: []client.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "controller-pod",
						Namespace: "controller-pod-namespace",
						UID:       types.UID("controller-pod-uid"),
					},
				},
			},
			expected: true,
		},
		{
			name: "should return false if the controller is not running on the workload cluster: name mismatch",
			currentControllerMetadata: &metav1.ObjectMeta{
				Name:      "controller-pod",
				Namespace: "controller-pod-namespace",
				UID:       types.UID("controller-pod-uid"),
			},
			clusterObjects: []client.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "controller-pod-mismatch",
						Namespace: "controller-pod-namespace",
						UID:       types.UID("controller-pod-uid"),
					},
				},
			},
			expected: false,
		},
		{
			name: "should return false if the controller is not running on the workload cluster: namespace mismatch",
			currentControllerMetadata: &metav1.ObjectMeta{
				Name:      "controller-pod",
				Namespace: "controller-pod-namespace",
				UID:       types.UID("controller-pod-uid"),
			},
			clusterObjects: []client.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "controller-pod",
						Namespace: "controller-pod-namespace-mismatch",
						UID:       types.UID("controller-pod-uid"),
					},
				},
			},
			expected: false,
		},
		{
			name: "should return false if the controller is not running on the workload cluster: uid mismatch",
			currentControllerMetadata: &metav1.ObjectMeta{
				Name:      "controller-pod",
				Namespace: "controller-pod-namespace",
				UID:       types.UID("controller-pod-uid"),
			},
			clusterObjects: []client.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "controller-pod",
						Namespace: "controller-pod-namespace",
						UID:       types.UID("controller-pod-uid-mismatch"),
					},
				},
			},
			expected: false,
		},
		{
			name: "should return false if the controller is not running on the workload cluster: no pod in cluster",
			currentControllerMetadata: &metav1.ObjectMeta{
				Name:      "controller-pod",
				Namespace: "controller-pod-namespace",
				UID:       types.UID("controller-pod-uid"),
			},
			clusterObjects: []client.Object{},
			expected:       false,
		},
		{
			name:                      "should return false if the controller is not running on the workload cluster: no controller metadata",
			currentControllerMetadata: nil,
			clusterObjects: []client.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "controller-pod",
						Namespace: "controller-pod-namespace",
						UID:       types.UID("controller-pod-uid"),
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			c := fake.NewClientBuilder().WithObjects(tt.clusterObjects...).Build()

			found, err := runningOnWorkloadCluster(ctx, tt.currentControllerMetadata, c)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(found).To(Equal(tt.expected))
		})
	}
}

func TestCreateRESTConfig(t *testing.T) {
	const (
		namespace   = "default"
		clusterName = "test-cluster"
	)

	kubeconfig := func(clusterFields, userFields string) string {
		return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://test-cluster.example.com:6443
%s
contexts:
- name: c
  context:
    cluster: c
    user: u
current-context: c
users:
- name: u
  user:
%s
`, clusterFields, userFields)
	}

	execUser := func(command string) string {
		return fmt.Sprintf(`    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: %s
      interactiveMode: Never`, command)
	}

	// client-go verifies that referenced files exist when parsing the kubeconfig.
	dir := t.TempDir()
	filePath := filepath.Join(dir, "file")
	if err := os.WriteFile(filePath, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name                        string
		kubeconfig                  string
		wantErr                     string
		allowedExecProviderCommands []string
		wantPluginPolicy            *clientcmdapi.PluginPolicy
	}{
		{
			name:       "inline credentials are accepted",
			kubeconfig: kubeconfig("    insecure-skip-tls-verify: true", "    token: token"),
		},
		{
			name:       "tokenFile is rejected",
			kubeconfig: kubeconfig("    insecure-skip-tls-verify: true", "    tokenFile: "+filePath),
			wantErr:    "BearerTokenFile is not supported in ClusterCache",
		},
		{
			name:       "client-certificate file is rejected",
			kubeconfig: kubeconfig("    insecure-skip-tls-verify: true", "    client-certificate: "+filePath+"\n    client-key: "+filePath),
			wantErr:    "TLSClientConfig.CertFile is not supported in ClusterCache",
		},
		{
			name:       "client-key file is rejected",
			kubeconfig: kubeconfig("    insecure-skip-tls-verify: true", "    client-certificate-data: ZGF0YQ==\n    client-key: "+filePath),
			wantErr:    "TLSClientConfig.KeyFile is not supported in ClusterCache",
		},
		{
			name:       "certificate-authority file is rejected",
			kubeconfig: kubeconfig("    certificate-authority: "+filePath, "    token: token"),
			wantErr:    "TLSClientConfig.CAFile is not supported in ClusterCache",
		},
		{
			name:       "exec provider is rejected by default",
			kubeconfig: kubeconfig("    insecure-skip-tls-verify: true", execUser("/usr/bin/sh")),
			wantErr:    "ExecProvider is not supported in ClusterCache",
		},
		{
			name:                        "exec provider is configured with client-go allowlist",
			kubeconfig:                  kubeconfig("    insecure-skip-tls-verify: true", execUser("/usr/local/bin/workload-identity")),
			allowedExecProviderCommands: []string{"/usr/local/bin/workload-identity", "/usr/local/bin/other"},
			wantPluginPolicy: &clientcmdapi.PluginPolicy{
				PolicyType: clientcmdapi.PluginPolicyAllowlist,
				Allowlist: []clientcmdapi.AllowlistEntry{
					{Command: "/usr/local/bin/workload-identity"},
					{Command: "/usr/local/bin/other"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			kubeconfigSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secret.Name(clusterName, secret.Kubeconfig),
					Namespace: namespace,
				},
				Data: map[string][]byte{
					secret.KubeconfigDataName: []byte(tt.kubeconfig),
				},
			}
			c := fake.NewClientBuilder().WithObjects(kubeconfigSecret).Build()

			clientConfig := &clusterAccessorClientConfig{AllowedExecProviderCommands: tt.allowedExecProviderCommands}
			restConfig, err := createRESTConfig(ctx, clientConfig, c, client.ObjectKey{Namespace: namespace, Name: clusterName})
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				g.Expect(restConfig).To(BeNil())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(restConfig).ToNot(BeNil())
			if tt.wantPluginPolicy != nil {
				g.Expect(restConfig.ExecProvider).ToNot(BeNil())
				g.Expect(restConfig.ExecProvider.PluginPolicy).To(Equal(*tt.wantPluginPolicy))
			}
		})
	}
}
