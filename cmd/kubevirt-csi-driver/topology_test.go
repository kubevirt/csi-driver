package main

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	klog "k8s.io/klog/v2"

	"kubevirt.io/csi-driver/pkg/kubevirt"
)

const zoneLabel = "topology.kubernetes.io/zone"

func TestNodeServiceTopology(t *testing.T) {
	zoneA := map[string]string{zoneLabel: "zone-a"}
	enabled := []string{"--enable-topology"}

	tests := []struct {
		name         string
		args         []string
		labels       map[string]string
		wantSegments map[string]string
		wantWarning  bool
	}{
		{name: "disabled, zone label", labels: zoneA},
		{name: "disabled, no zone label"},
		{name: "disabled, empty zone label", labels: map[string]string{zoneLabel: ""}},
		{
			name:         "enabled, zone label",
			args:         enabled,
			labels:       map[string]string{zoneLabel: "zone-a", "kubernetes.io/hostname": "worker-0"},
			wantSegments: zoneA,
		},
		{name: "enabled, no zone label", args: enabled, wantWarning: true},
		{name: "enabled, empty zone label", args: enabled, labels: map[string]string{zoneLabel: ""}, wantWarning: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseConfig(append([]string{"--run-controller-service=false", "--node-name=worker-0"}, tt.args...))
			if err != nil {
				t.Fatalf("parseConfig() error = %v", err)
			}
			cfg.tenantClientset = fake.NewSimpleClientset(&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "worker-0",
					Labels:      tt.labels,
					Annotations: map[string]string{"cluster.x-k8s.io/cluster-namespace": "my-namespace"},
				},
				Spec: corev1.NodeSpec{ProviderID: "kubevirt://my-vm"},
			})

			warnings := captureWarnings(t)
			driver, err := initializeDriver(cfg)
			if err != nil {
				t.Fatalf("initializeDriver() error = %v", err)
			}

			info, err := driver.NodeGetInfo(context.Background(), &csi.NodeGetInfoRequest{})
			if err != nil {
				t.Fatalf("NodeGetInfo() error = %v", err)
			}
			if info.GetNodeId() != "my-namespace/my-vm" {
				t.Errorf("node ID = %q, want %q", info.GetNodeId(), "my-namespace/my-vm")
			}
			if tt.wantSegments == nil && info.GetAccessibleTopology() != nil {
				t.Errorf("topology = %v, want none", info.GetAccessibleTopology())
			}
			if got := info.GetAccessibleTopology().GetSegments(); !reflect.DeepEqual(got, tt.wantSegments) {
				t.Errorf("segments = %v, want %v", got, tt.wantSegments)
			}

			if !tt.wantWarning {
				if warnings.Len() > 0 {
					t.Errorf("unexpected warning: %s", warnings)
				}
				return
			}
			if got := strings.Count(warnings.String(), "\n"); got != 1 {
				t.Errorf("got %d warnings, want 1: %s", got, warnings)
			}
			for _, want := range []string{"worker-0", zoneLabel, "restart"} {
				if !strings.Contains(warnings.String(), want) {
					t.Errorf("warning should mention %q, got: %s", want, warnings)
				}
			}
		})
	}
}

func TestControllerServiceTopology(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "default", want: false},
		{name: "disabled", args: []string{"--enable-topology=false"}, want: false},
		{name: "enabled", args: []string{"--enable-topology"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseConfig(append([]string{"--run-node-service=false", "--infra-cluster-labels=a=b"}, tt.args...))
			if err != nil {
				t.Fatalf("parseConfig() error = %v", err)
			}
			cfg.infraClientset = fake.NewSimpleClientset()
			cfg.virtClient = &noVirtClient{}

			driver, err := initializeDriver(cfg)
			if err != nil {
				t.Fatalf("initializeDriver() error = %v", err)
			}
			res, err := driver.GetPluginCapabilities(context.Background(), &csi.GetPluginCapabilitiesRequest{})
			if err != nil {
				t.Fatalf("GetPluginCapabilities() error = %v", err)
			}
			got := false
			for _, capability := range res.GetCapabilities() {
				if capability.GetService().GetType() == csi.PluginCapability_Service_VOLUME_ACCESSIBILITY_CONSTRAINTS {
					got = true
				}
			}
			if got != tt.want {
				t.Errorf("reports VOLUME_ACCESSIBILITY_CONSTRAINTS = %v, want %v", got, tt.want)
			}
			if !tt.want {
				return
			}

			// Only a controller service with topology enabled looks at the
			// requested topology, and it refuses one without a zone.
			_, err = driver.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
				Name: "pvc-1",
				VolumeCapabilities: []*csi.VolumeCapability{{
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
				}},
				AccessibilityRequirements: &csi.TopologyRequirement{Preferred: []*csi.Topology{{}}},
			})
			if status.Code(err) != codes.InvalidArgument {
				t.Errorf("CreateVolume() error = %v, want InvalidArgument", err)
			}
		})
	}
}

// noVirtClient is a client for tests that must not reach the infra cluster:
// every call to it panics.
type noVirtClient struct {
	kubevirt.Client
}

// captureWarnings returns a buffer with the warnings that klog writes until the
// end of the test.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	warnings := &bytes.Buffer{}
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	klog.SetOutputBySeverity("WARNING", warnings)
	t.Cleanup(func() {
		klog.SetOutput(io.Discard)
		klog.LogToStderr(true)
	})
	return warnings
}
