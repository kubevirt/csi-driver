package service

import (
	"time"

	"k8s.io/client-go/kubernetes"
	klog "k8s.io/klog/v2"

	"kubevirt.io/csi-driver/pkg/kubevirt"
	"kubevirt.io/csi-driver/pkg/util"
)

var (
	// VendorVersion is the vendor version set by ldflags at build time
	VendorVersion = "0.2.0"
	// VendorName is the CSI driver unique name, must match the storage class provisioner value.
	VendorName = "csi.kubevirt.io"
)

// KubevirtCSIDriver implements a complete CSI service
type KubevirtCSIDriver struct {
	*IdentityService
	*ControllerService
	*NodeService
}

// NewKubevirtCSIDriver returns a new unconfigured KubeVirtCSIDriver.
func NewKubevirtCSIDriver() *KubevirtCSIDriver {
	return &KubevirtCSIDriver{}
}

// WithIdentityService configures the Identity Service of the KubeVirtCSIDriver
// with the provided clientset. With enableTopology it reports that volumes are
// not accessible from every node.
func (d *KubevirtCSIDriver) WithIdentityService(
	identityClientset kubernetes.Interface,
	enableTopology bool,
) *KubevirtCSIDriver {
	d.IdentityService = NewIdentityService(identityClientset, enableTopology)
	return d
}

// WithControllerService creates a ControllerService and store it in the
// KubeVirtCSIDriver with the provided parameters.
func (d *KubevirtCSIDriver) WithControllerService(
	virtClient kubevirt.Client,
	infraClusterNamespace string,
	infraClusterLabels map[string]string,
	storageClassEnforcement util.StorageClassEnforcement,
	vmiHotplugFallback bool,
	dvProvisioningCheckTimeout time.Duration,
	enableTopology bool,
) *KubevirtCSIDriver {
	d.ControllerService = NewControllerService(
		virtClient,
		infraClusterNamespace,
		infraClusterLabels,
		storageClassEnforcement,
		vmiHotplugFallback,
		dvProvisioningCheckTimeout,
		enableTopology,
	)
	return d
}

// WithNodeService creates a NodeService targeting the provided node in the
// provided zone. With an empty zone the node reports none.
func (d *KubevirtCSIDriver) WithNodeService(
	nodeID string,
	zone string,
) *KubevirtCSIDriver {
	d.NodeService = NewNodeService(nodeID, zone)
	return d
}

// Run will initiate the grpc services Identity, Controller, and Node.
func (driver *KubevirtCSIDriver) Run(endpoint string) {
	// run the gRPC server
	klog.Info("Setting the rpc server")

	s := NewNonBlockingGRPCServer()
	s.Start(endpoint, driver.IdentityService, driver.ControllerService, driver.NodeService)
	s.Wait()
}
