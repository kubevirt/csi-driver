package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	klog "k8s.io/klog/v2"

	"kubevirt.io/csi-driver/pkg/service"
	"kubevirt.io/csi-driver/pkg/util"
)

func main() {
	// Pass arguments to parseConfig skipping the binary name.
	cfg, err := parseConfig(os.Args[1:])
	if err != nil {
		os.Exit(1)
	}

	if err := prechecks(); err != nil {
		klog.Fatalf("Prechecks failed: %s", err)
	}

	driver, err := initializeDriver(cfg)
	if err != nil {
		klog.Fatalf("Failed to initialize driver: %s", err)
	}

	driver.Run(cfg.endpoint)
	os.Exit(0)
}

// parseConfig builds the required config struct to run the driver based on the
// flags and environment variables.
func parseConfig(args []string) (*config, error) {
	fs := flag.NewFlagSet("kubevirt-csi-driver", flag.ContinueOnError)
	klog.InitFlags(fs)

	cfg := &config{}
	fs.StringVar(&cfg.endpoint, "endpoint", "unix:/csi/csi.sock", "CSI endpoint")
	fs.StringVar(&cfg.nodeName, "node-name", "", "The node name - the node this pods runs on")
	fs.StringVar(&cfg.infraClusterNamespace, "infra-cluster-namespace", "", "The infra-cluster namespace")
	fs.StringVar(&cfg.infraClusterKubeconfig, "infra-cluster-kubeconfig", "", "the infra-cluster kubeconfig file. If not set, defaults to in cluster config.")
	fs.StringVar(&cfg.infraClusterLabels, "infra-cluster-labels", "", "The infra-cluster labels to use when creating resources in infra cluster. 'name=value' fields separated by a comma")
	fs.StringVar(&cfg.volumePrefix, "volume-prefix", "pvc", "The prefix expected for persistent volumes")

	fs.StringVar(&cfg.tenantClusterKubeconfig, "tenant-cluster-kubeconfig", "", "the tenant cluster kubeconfig file. If not set, defaults to in cluster config.")

	fs.BoolVar(&cfg.runNodeService, "run-node-service", true, "Specifies whether or not to run the node service, the default is true")
	fs.BoolVar(&cfg.runControllerService, "run-controller-service", true, "Specifies whether or not to run the controller service, the default is true")
	fs.BoolVar(&cfg.enableVMIHotplugFallback, "enable-vmi-hotplug-fallback", true, "Specifies whether or not to hot-unplug a volume from a VM-owned VMI when it is not in the VM spec. Requires the KubeVirt HotplugVolumes feature gate; set to false with DeclarativeHotplugVolumes. The default is true")
	fs.DurationVar(&cfg.dvProvisioningCheckTimeout, "dv-provisioning-check-timeout", 30*time.Second, "How long CreateVolume waits to detect a definitive provisioning failure (e.g. quota exceeded) on the management cluster before returning success optimistically. Must be less than the external-provisioner --timeout value.")
	fs.BoolVar(&cfg.enableTopology, "enable-topology", false, "Specifies whether or not to report the zone (the "+corev1.LabelTopologyZone+" label) of tenant nodes and of new volumes. Set it on both the controller and the node service, and only when the tenant nodes have the label: external-provisioner creates no volumes for a node without a zone. The default is false")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	cfg.infraStorageClassEnforcement = os.Getenv("INFRA_STORAGE_CLASS_ENFORCEMENT")

	return cfg, nil
}

// prechecks performs validation checks on the configuration provided.
func prechecks() error {
	if service.VendorVersion == "" {
		return errors.New("VendorVersion must be set at compile time")
	}

	return nil
}

// initializeDriver instantiates a KubeVirtCSIDriver.
func initializeDriver(cfg *config) (*service.KubevirtCSIDriver, error) {
	klog.V(2).Infof("Driver vendor %v %v", service.VendorName, service.VendorVersion)

	driver := service.NewKubevirtCSIDriver()
	var err error

	if cfg.runControllerService {
		driver, err = configureControllerService(cfg, driver)
		if err != nil {
			return nil, fmt.Errorf("failed to configure controller service: %w", err)
		}
	}

	if cfg.runNodeService {
		driver, err = configureNodeService(cfg, driver)
		if err != nil {
			return nil, fmt.Errorf("failed to configure node service: %w", err)
		}
	}

	return driver, nil
}

// configureControllerService prepares the required clients and configuration for a
// KubeVirtCSIDriver with controller service.
func configureControllerService(cfg *config, driver *service.KubevirtCSIDriver) (*service.KubevirtCSIDriver, error) {
	// Configure labels and storage class enforcement.
	infraClusterLabelsMap, err := parseLabels(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to parse labels: %w", err)
	}
	klog.V(5).Infof("Storage class enforcement string: \n%s", cfg.infraStorageClassEnforcement)
	storageClassEnforcement, err := configureStorageClassEnforcement(cfg.infraStorageClassEnforcement)
	if err != nil {
		return nil, fmt.Errorf("failed to configure storage class enforcement: %w", err)
	}
	if err := validateInfraStorageClassLabels(infraClusterLabelsMap, storageClassEnforcement); err != nil {
		return nil, fmt.Errorf("failed to configure storage class enforcement: %w", err)
	}

	identityClientset, err := cfg.getInfraClientset()
	if err != nil {
		return nil, err
	}

	virtClient, err := cfg.getVirtClient(infraClusterLabelsMap, storageClassEnforcement)
	if err != nil {
		return nil, err
	}

	return driver.
		WithControllerService(
			virtClient,
			cfg.infraClusterNamespace,
			infraClusterLabelsMap,
			storageClassEnforcement,
			cfg.enableVMIHotplugFallback,
			cfg.dvProvisioningCheckTimeout,
			cfg.enableTopology,
		).
		WithIdentityService(
			identityClientset,
			cfg.enableTopology,
		), nil
}

// configureNodeService prepares the required clients and configuration for a
// KubeVirtCSIDriver with node service.
func configureNodeService(cfg *config, driver *service.KubevirtCSIDriver) (*service.KubevirtCSIDriver, error) {
	// Get tenant clientset.
	tenantClientset, err := cfg.getTenantClientset()
	if err != nil {
		return nil, err
	}

	// Get node ID.
	if cfg.nodeName == "" {
		return nil, errors.New("cannot start NodeService without a node name")
	}
	node, err := tenantClientset.CoreV1().Nodes().Get(context.Background(), cfg.nodeName, v1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to find node by name %v: %w", cfg.nodeName, err)
	}
	nodeID, err := resolveNodeID(node.Spec.ProviderID, node.Annotations)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve infra VM for node %q: %w", cfg.nodeName, err)
	}
	klog.Infof("Node name: %q, Node ID: %q", cfg.nodeName, nodeID)

	zone := ""
	if cfg.enableTopology {
		zone = resolveNodeZone(node)
	}

	return driver.
		WithNodeService(
			nodeID,
			zone,
		).
		WithIdentityService(
			tenantClientset,
			cfg.enableTopology,
		), nil
}

func configureStorageClassEnforcement(infraStorageClassEnforcement string) (util.StorageClassEnforcement, error) {
	if infraStorageClassEnforcement == "" {
		return util.StorageClassEnforcement{
			AllowAll:     true,
			AllowDefault: true,
		}, nil
	}

	// Parse yaml
	var storageClassEnforcement util.StorageClassEnforcement
	err := yaml.Unmarshal([]byte(infraStorageClassEnforcement), &storageClassEnforcement)
	if err != nil {
		return storageClassEnforcement, fmt.Errorf("failed to parse infra-storage-class-enforcement %w", err)
	}
	return storageClassEnforcement, nil
}

// validateInfraStorageClassLabels rejects a per-class label that uses a key
// from the cluster-wide infra labels. Those keys are the ownership check on
// DataVolumes, PVCs and snapshots, so overriding one would make the driver
// reject a volume it created.
func validateInfraStorageClassLabels(clusterLabels map[string]string, enforcement util.StorageClassEnforcement) error {
	for className, classLabels := range enforcement.InfraStorageClassLabels {
		if className == "" {
			return errors.New("infraStorageClassLabels contains an empty storage class name")
		}
		for key, value := range classLabels {
			if errs := validation.IsQualifiedName(key); len(errs) > 0 {
				return fmt.Errorf("infraStorageClassLabels for storage class %q has invalid label key %q: %s", className, key, strings.Join(errs, "; "))
			}
			if errs := validation.IsValidLabelValue(value); len(errs) > 0 {
				return fmt.Errorf("infraStorageClassLabels for storage class %q has invalid value for label %q: %s", className, key, strings.Join(errs, "; "))
			}
			if _, exists := clusterLabels[key]; exists {
				return fmt.Errorf("infraStorageClassLabels for storage class %q must not override cluster label %q", className, key)
			}
		}
	}
	return nil
}

func parseLabels(cfg *config) (map[string]string, error) {
	infraClusterLabelsMap := map[string]string{}

	if cfg.infraClusterLabels == "" {
		return nil, errors.New("infra-cluster-labels must be set")
	}

	labelStrings := strings.Split(cfg.infraClusterLabels, ",")
	for _, label := range labelStrings {
		labelPair := strings.SplitN(label, "=", 2)
		if len(labelPair) != 2 {
			return nil, errors.New("bad labels format. Should be 'key=value,key=value,...'")
		}
		infraClusterLabelsMap[labelPair[0]] = labelPair[1]
	}

	return infraClusterLabelsMap, nil
}

// resolveNodeZone returns the zone of the node. When the node has no zone label
// or an empty one it logs a warning and returns "", so that the driver still
// starts and volumes without a zone, such as those made before topology was
// enabled, can be used on the node. A volume with a zone cannot be used there.
func resolveNodeZone(node *corev1.Node) string {
	zone := node.Labels[corev1.LabelTopologyZone]
	if zone == "" {
		klog.Warningf("Node %q has no value for label %q, so it reports no zone and no new volumes can be provisioned for it. "+
			"The label is read once at start: after setting it, restart the kubevirt-csi-node pod on this node", node.Name, corev1.LabelTopologyZone)
		return ""
	}
	klog.Infof("Node %q is in zone %q", node.Name, zone)
	return zone
}

// resolveNodeID resolves the infra cluster VM name and namespace from the node's providerID or annotations.
// It returns the nodeID in the format "namespace/name" or an error if resolution fails.
func resolveNodeID(providerID string, annotations map[string]string) (string, error) {
	var vmName, vmNamespace string

	if strings.HasPrefix(providerID, "kubevirt://") {
		vmName = strings.TrimPrefix(providerID, "kubevirt://")
		if annotations != nil {
			vmNamespace = annotations["cluster.x-k8s.io/cluster-namespace"]
		}
	} else {
		// Fallback to annotations if providerID is empty or not kubevirt://
		if annotations != nil {
			vmName = annotations["csi.kubevirt.io/infra-vm-name"]
			vmNamespace = annotations["csi.kubevirt.io/infra-vm-namespace"]
		}
	}

	if vmName == "" || vmNamespace == "" {
		return "", errors.New("vmName or vmNamespace not found. " +
			"Ensure the node has a valid providerID (kubevirt://) with annotation 'cluster.x-k8s.io/cluster-namespace', " +
			"or set annotations 'csi.kubevirt.io/infra-vm-name' and 'csi.kubevirt.io/infra-vm-namespace' on the node. " +
			"After setting the annotations, restart the kubevirt-csi-node pod on this node for the changes to take effect")
	}

	return fmt.Sprintf("%s/%s", vmNamespace, vmName), nil
}
