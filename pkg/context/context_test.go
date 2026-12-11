package context

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // suppress complaining on Deprecated package
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

func TestIsControlPlaneMachine(t *testing.T) {
	tests := []struct {
		name     string
		machine  *infrav1.NutanixMachine
		expected bool
	}{
		{
			name:     "control plane machine",
			expected: true,
			machine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						capiv1beta1.MachineControlPlaneNameLabel: "",
					},
				},
			},
		},
		{
			name:     "worker machine",
			expected: false,
			machine: &infrav1.NutanixMachine{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{},
				},
			},
		},
		{
			name:     "nil machine",
			expected: false,
			machine:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsControlPlaneMachine(tt.machine); got != tt.expected {
				t.Errorf("IsControlPlaneMachine() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestClusterName(t *testing.T) {
	t.Run("prefers CAPI Cluster name", func(t *testing.T) {
		clctx := &ClusterContext{
			Cluster: &capiv1beta2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "t2n1-15"}},
			NutanixCluster: &infrav1.NutanixCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "t2n1-15-8m874",
					Labels: map[string]string{capiv1beta2.ClusterNameLabel: "t2n1-15"},
				},
			},
		}
		assert.Equal(t, "t2n1-15", clctx.ClusterName())
	})

	t.Run("falls back to NutanixCluster cluster-name label", func(t *testing.T) {
		clctx := &ClusterContext{
			NutanixCluster: &infrav1.NutanixCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "t2n1-15-8m874",
					Labels: map[string]string{capiv1beta2.ClusterNameLabel: "t2n1-15"},
				},
			},
		}
		assert.Equal(t, "t2n1-15", clctx.ClusterName())
	})

	t.Run("returns empty when neither Cluster nor label is set", func(t *testing.T) {
		clctx := &ClusterContext{
			NutanixCluster: &infrav1.NutanixCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "t2n1-15-8m874"},
			},
		}
		assert.Equal(t, "", clctx.ClusterName())
	})
}

func TestGetNutanixMachinesInCluster(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	require.NoError(t, capiv1beta2.AddToScheme(scheme))

	t.Run("lists machines by CAPI Cluster name when names diverge", func(t *testing.T) {
		// ClusterClass / topology: Cluster name != NutanixCluster name.
		capiClusterName := "t2n1-15"
		ntnxClusterName := "t2n1-15-8m874"

		labeledMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "worker-1",
				Namespace: "default",
				Labels: map[string]string{
					capiv1beta2.ClusterNameLabel: capiClusterName,
				},
			},
		}
		otherClusterMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "other-worker",
				Namespace: "default",
				Labels: map[string]string{
					capiv1beta2.ClusterNameLabel: "other-cluster",
				},
			},
		}
		// Machine wrongly labeled with the infra name must not match.
		mislabeledByInfraName := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mislabeled",
				Namespace: "default",
				Labels: map[string]string{
					capiv1beta2.ClusterNameLabel: ntnxClusterName,
				},
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			labeledMachine, otherClusterMachine, mislabeledByInfraName,
		).Build()

		clctx := &ClusterContext{
			Context: context.Background(),
			Cluster: &capiv1beta2.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: capiClusterName, Namespace: "default"},
			},
			NutanixCluster: &infrav1.NutanixCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      ntnxClusterName,
					Namespace: "default",
					Labels:    map[string]string{capiv1beta2.ClusterNameLabel: capiClusterName},
				},
			},
		}

		machines, err := clctx.GetNutanixMachinesInCluster(fakeClient)
		require.NoError(t, err)
		require.Len(t, machines, 1)
		assert.Equal(t, "worker-1", machines[0].Name)
	})

	t.Run("falls back to cluster-name label when Cluster is unset", func(t *testing.T) {
		capiClusterName := "t2n1-15"
		ntnxClusterName := "t2n1-15-8m874"

		labeledMachine := &infrav1.NutanixMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "worker-1",
				Namespace: "default",
				Labels: map[string]string{
					capiv1beta2.ClusterNameLabel: capiClusterName,
				},
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(labeledMachine).Build()

		clctx := &ClusterContext{
			Context: context.Background(),
			NutanixCluster: &infrav1.NutanixCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      ntnxClusterName,
					Namespace: "default",
					Labels:    map[string]string{capiv1beta2.ClusterNameLabel: capiClusterName},
				},
			},
		}

		machines, err := clctx.GetNutanixMachinesInCluster(fakeClient)
		require.NoError(t, err)
		require.Len(t, machines, 1)
		assert.Equal(t, "worker-1", machines[0].Name)
	})

	t.Run("returns error when cluster name cannot be determined", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

		clctx := &ClusterContext{
			Context: context.Background(),
			NutanixCluster: &infrav1.NutanixCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "t2n1-15-8m874", Namespace: "default"},
			},
		}

		_, err := clctx.GetNutanixMachinesInCluster(fakeClient)
		assert.Error(t, err)
	})

	t.Run("returns empty list when no machines match", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

		clctx := &ClusterContext{
			Context: context.Background(),
			Cluster: &capiv1beta2.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: "t2n1-15", Namespace: "default"},
			},
			NutanixCluster: &infrav1.NutanixCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "t2n1-15-8m874", Namespace: "default"},
			},
		}

		machines, err := clctx.GetNutanixMachinesInCluster(fakeClient)
		require.NoError(t, err)
		assert.Empty(t, machines)
	})
}
