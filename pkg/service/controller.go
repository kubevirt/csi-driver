package service

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v6/apis/volumesnapshot/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	client "kubevirt.io/csi-driver/pkg/kubevirt"
	"kubevirt.io/csi-driver/pkg/util"
)

const (
	busParameter    = "bus"
	busDefaultValue = kubevirtv1.DiskBus("scsi")
	serialParameter = "serial"

	ErrVolumeAttachedMessage = "volume is attached to another VM"

	// defaultDVProvisioningCheckTimeout is used when no explicit timeout is
	// configured via --dv-provisioning-check-timeout.  Keep this well below
	// the external-provisioner --timeout (default 60 s) so the CSI call
	// completes within the provisioner's deadline.
	defaultDVProvisioningCheckTimeout = 30 * time.Second
)

var (
	unallowedStorageClass = status.Error(codes.InvalidArgument, "infraStorageclass is not in the allowed list")
)

// ControllerService implements the controller interface. See README for details.
type ControllerService struct {
	csi.UnimplementedControllerServer
	virtClient              client.Client
	infraClusterNamespace   string
	infraClusterLabels      map[string]string
	storageClassEnforcement util.StorageClassEnforcement
	vmiHotplugFallback      bool
	// dvProvisioningCheckTimeout overrides defaultDVProvisioningCheckTimeout
	// when set to a positive value via --dv-provisioning-check-timeout at
	// startup.  A zero value (the default) falls back to
	// defaultDVProvisioningCheckTimeout.
	dvProvisioningCheckTimeout time.Duration
	// enableTopology makes CreateVolume answer with the zone of the volume.
	enableTopology bool
}

// provisioningCheckTimeout returns the effective DataVolume provisioning check
// timeout.  A zero or negative value means "not configured", so the default
// is used.
func (c *ControllerService) provisioningCheckTimeout() time.Duration {
	if c.dvProvisioningCheckTimeout > 0 {
		return c.dvProvisioningCheckTimeout
	}
	return defaultDVProvisioningCheckTimeout
}

// dataVolumeLabels returns the cluster-wide infra labels plus the labels
// configured for this infra storage class. The shared cluster map is copied
// so a per-class entry cannot change it. An empty class name is the infra
// default class and gets no extra labels.
func (c *ControllerService) dataVolumeLabels(storageClassName string) map[string]string {
	labels := make(map[string]string, len(c.infraClusterLabels))
	for key, value := range c.infraClusterLabels {
		labels[key] = value
	}
	if storageClassName == "" {
		return labels
	}
	for key, value := range c.storageClassEnforcement.InfraStorageClassLabels[storageClassName] {
		labels[key] = value
	}
	return labels
}

// NewControllerService creates a new instance of ControllerService.
func NewControllerService(
	virtClient client.Client,
	infraClusterNamespace string,
	infraClusterLabels map[string]string,
	storageClassEnforcement util.StorageClassEnforcement,
	vmiHotplugFallback bool,
	dvProvisioningCheckTimeout time.Duration,
	enableTopology bool,
) *ControllerService {
	return &ControllerService{
		virtClient:                 virtClient,
		infraClusterNamespace:      infraClusterNamespace,
		infraClusterLabels:         infraClusterLabels,
		storageClassEnforcement:    storageClassEnforcement,
		vmiHotplugFallback:         vmiHotplugFallback,
		dvProvisioningCheckTimeout: dvProvisioningCheckTimeout,
		enableTopology:             enableTopology,
	}
}

var controllerCaps = []csi.ControllerServiceCapability_RPC_Type{
	csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
	csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME, // attach/detach
	csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
	csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
	csi.ControllerServiceCapability_RPC_CLONE_VOLUME,
	csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
}

func (c *ControllerService) validateCreateVolumeRequest(req *csi.CreateVolumeRequest) (bool, error) {
	if req == nil {
		return false, status.Error(codes.InvalidArgument, "missing request")
	}
	// Check arguments
	if len(req.GetName()) == 0 {
		return false, status.Error(codes.InvalidArgument, "name missing in request")
	}
	caps := req.GetVolumeCapabilities()

	if caps == nil {
		return false, status.Error(codes.InvalidArgument, "volume capabilities missing in request")
	}

	isBlock, isRWX, err := getAccessMode(caps)
	if err != nil {
		return false, err
	}

	if isRWX && !isBlock {
		return false, status.Error(codes.InvalidArgument, "non-block volume with RWX access mode is not supported")
	}

	if c.storageClassEnforcement.AllowAll {
		return isRWX, nil
	}

	storageClassName := req.Parameters[client.InfraStorageClassNameParameter]
	if storageClassName == "" {
		if c.storageClassEnforcement.AllowDefault {
			return isRWX, nil
		} else {
			return false, unallowedStorageClass
		}
	}
	if !util.Contains(c.storageClassEnforcement.AllowList, storageClassName) {
		return false, unallowedStorageClass
	}

	return isRWX, nil
}

func getAccessMode(caps []*csi.VolumeCapability) (isBlock, isRWX bool, err error) {
	for _, capability := range caps {
		if capability != nil {
			if capability.GetBlock() != nil {
				isBlock = true
			}

			if am := capability.GetAccessMode(); am != nil {
				isRWX, err = hasRWXCapabiltyAccessMode(am)
			}
		}
	}

	return isBlock, isRWX, err
}

// hasRWXCapabiltyAccessMode will return whether a volume is RWX. It may also
// return an error if the received access mode is unknown.
//
// Parameters:
//   - cap: Volume Capability AccessMode.
//
// Returns:
//   - bool: True if the capability represents an RWX volume.
//   - error: Unsupported capability.
func hasRWXCapabiltyAccessMode(cap *csi.VolumeCapability_AccessMode) (bool, error) {
	switch cap.GetMode() {
	case
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
		return false, nil
	case
		csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER:
		return true, nil
	}
	return false, fmt.Errorf("unknown volume capability")
}

// CreateVolume Create a new DataVolume.
// The new DataVolume.Name is csi.Volume.VolumeID.
// The new DataVolume.ID is used as the disk serial.
func (c *ControllerService) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req != nil {
		klog.V(3).Infof("Create Volume Request: %s", req.String())
	}
	isRWX, err := c.validateCreateVolumeRequest(req)
	if err != nil {
		return nil, err
	}

	var topology []*csi.Topology
	if c.enableTopology {
		topology, err = accessibleTopology(req.GetAccessibilityRequirements())
		if err != nil {
			return nil, err
		}
	}

	// Prepare parameters for the DataVolume
	storageClassName := req.Parameters[client.InfraStorageClassNameParameter]
	storageSize := req.GetCapacityRange().GetRequiredBytes()
	dvName := req.Name
	value, ok := req.Parameters[busParameter]
	var bus kubevirtv1.DiskBus
	if ok {
		bus = kubevirtv1.DiskBus(value)
	} else {
		bus = busDefaultValue
	}

	// Create DataVolume object
	source, err := c.determineDvSource(ctx, req)
	if err != nil {
		return nil, err
	}
	// Once there is a mechanism in CDI to allow cloning from a PVC that is in use by a pod, we can remove this
	sourcePVCName := ""
	if source.PVC != nil {
		// This is a CSI clone, unfortunately CDI doesn't allow cloning of PVCs that are
		// in use by a pod. So we need to do a PVC csi clone instead
		sourcePVCName = source.PVC.Name
		source = nil
	}

	dv := &cdiv1.DataVolume{
		TypeMeta: v1.TypeMeta{
			Kind:       "DataVolume",
			APIVersion: cdiv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: v1.ObjectMeta{
			Name:      dvName,
			Namespace: c.infraClusterNamespace,
			Labels:    c.dataVolumeLabels(storageClassName),
			Annotations: map[string]string{
				"cdi.kubevirt.io/storage.deleteAfterCompletion": "false",
			},
		},
		Spec: cdiv1.DataVolumeSpec{
			Storage: &cdiv1.StorageSpec{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: *resource.NewScaledQuantity(storageSize, 0)},
				},
			},
			Source: source,
		},
	}

	// Once there is a mechanism in CDI to allow cloning from a PVC that is in use by a pod, we can remove this
	if sourcePVCName != "" {
		dv.Spec.Storage.DataSourceRef = &corev1.TypedObjectReference{
			Kind: "PersistentVolumeClaim",
			Name: sourcePVCName,
		}
	}

	if isRWX {
		dv.Spec.Storage.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
	}

	// Only set the storageclass if it is defined. Otherwise we use the
	// default storage class which means leaving the storageclass empty
	// (nil) on the PVC
	if storageClassName != "" {
		dv.Spec.Storage.StorageClassName = &storageClassName
	}

	if existingDv, err := c.virtClient.GetDataVolume(ctx, c.infraClusterNamespace, dvName); errors.IsNotFound(err) {
		// Create DataVolume
		klog.Infof("creating new DataVolume %s/%s", c.infraClusterNamespace, req.Name)
		dv, err = c.virtClient.CreateDataVolume(ctx, c.infraClusterNamespace, dv)
		if err != nil {
			klog.Error("failed creating DataVolume " + dvName)
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		if existingDv != nil && existingDv.Spec.Storage != nil {
			// Verify capacity of original matches requested size.
			existingRequest := existingDv.Spec.Storage.Resources.Requests[corev1.ResourceStorage]
			newRequest := dv.Spec.Storage.Resources.Requests[corev1.ResourceStorage]
			if newRequest.Cmp(existingRequest) != 0 {
				return nil, status.Error(codes.AlreadyExists, "Requested storage size does not match existing size")
			}
			dv = existingDv
		}
	}

	// Verify the DataVolume can actually be provisioned on the management cluster.
	// This detects early, definitive failures (e.g. quota exceeded) and
	// propagates them to the guest as a proper CSI error so the guest PVC
	// stays Pending with an informative event rather than appearing Bound
	// against a management-cluster PVC that is stuck Pending.
	// A timeout (no definitive outcome yet) is treated as transient and does
	// not block the response – the external-provisioner will retry.
	if err := c.virtClient.WaitForDataVolumeProvisionable(ctx, c.infraClusterNamespace, dvName, c.provisioningCheckTimeout()); err != nil {
		klog.Errorf("DataVolume %s/%s provisioning check failed: %v", c.infraClusterNamespace, dvName, err)
		return nil, err
	}

	// Prepare serial for disk
	serial := string(dv.GetUID())

	// Return response
	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			CapacityBytes: storageSize,
			VolumeId:      dvName,
			VolumeContext: map[string]string{
				busParameter:    string(bus),
				serialParameter: serial,
			},
			ContentSource:      req.GetVolumeContentSource(),
			AccessibleTopology: topology,
		},
	}, nil
}

// accessibleTopology returns the zone a new volume is accessible from: the zone
// of the first preferred topology or, when none is preferred, of the first
// requisite one. With the volume binding mode WaitForFirstConsumer, the first
// preferred topology is that of the node the scheduler selected.
// It returns nil when the request has no topology, and an error when the
// topology to use has no zone, because the volume would get no node affinity.
func accessibleTopology(requirement *csi.TopologyRequirement) ([]*csi.Topology, error) {
	topologies := requirement.GetPreferred()
	if len(topologies) == 0 {
		topologies = requirement.GetRequisite()
	}
	if len(topologies) == 0 {
		return nil, nil
	}
	zone := topologies[0].GetSegments()[corev1.LabelTopologyZone]
	if zone == "" {
		return nil, status.Errorf(codes.InvalidArgument, "requested topology has no value for %q", corev1.LabelTopologyZone)
	}
	return []*csi.Topology{
		{Segments: map[string]string{corev1.LabelTopologyZone: zone}},
	}, nil
}

func (c *ControllerService) determineDvSource(ctx context.Context, req *csi.CreateVolumeRequest) (*cdiv1.DataVolumeSource, error) {
	res := &cdiv1.DataVolumeSource{}
	if req.GetVolumeContentSource() != nil {
		source := req.GetVolumeContentSource()
		switch source.Type.(type) {
		case *csi.VolumeContentSource_Snapshot:
			if snapshot, err := c.virtClient.GetVolumeSnapshot(ctx, c.infraClusterNamespace, source.GetSnapshot().GetSnapshotId()); errors.IsNotFound(err) {
				return nil, status.Errorf(codes.NotFound, "source snapshot content %s not found", source.GetSnapshot().GetSnapshotId())
			} else if err != nil {
				return nil, err
			} else if snapshot != nil {
				if snapshotSource := source.GetSnapshot(); snapshotSource != nil {
					res.Snapshot = &cdiv1.DataVolumeSourceSnapshot{
						Name:      snapshot.Name,
						Namespace: c.infraClusterNamespace,
					}
				}
			}
		case *csi.VolumeContentSource_Volume:
			if volume, err := c.virtClient.GetDataVolume(ctx, c.infraClusterNamespace, source.GetVolume().GetVolumeId()); errors.IsNotFound(err) {
				return nil, status.Errorf(codes.NotFound, "source volume content %s not found", source.GetVolume().GetVolumeId())
			} else if err != nil {
				return nil, err
			} else if volume != nil {
				if volumeSource := source.GetVolume(); volumeSource != nil {
					res.PVC = &cdiv1.DataVolumeSourcePVC{
						Name:      volume.Name,
						Namespace: c.infraClusterNamespace,
					}
				}
			}
		default:
			return nil, status.Error(codes.InvalidArgument, "unknown content type")
		}
	} else {
		res.Blank = &cdiv1.DataVolumeBlankImage{}
	}
	return res, nil
}

func (c *ControllerService) validateDeleteVolumeRequest(req *csi.DeleteVolumeRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	// Check arguments
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	return nil
}

// DeleteVolume removes the data volume from kubevirt
func (c *ControllerService) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if req != nil {
		klog.V(3).Infof("Delete Volume Request: %s", req.String())
	}
	if err := c.validateDeleteVolumeRequest(req); err != nil {
		return nil, err
	}
	dvName := req.VolumeId
	klog.V(3).Infof("Removing data volume with %s", dvName)

	err := c.virtClient.DeleteDataVolume(ctx, c.infraClusterNamespace, dvName)
	if err != nil {
		klog.Error("failed deleting DataVolume " + dvName)
		return nil, err
	}

	return &csi.DeleteVolumeResponse{}, nil
}

func (c *ControllerService) validateControllerPublishVolumeRequest(req *csi.ControllerPublishVolumeRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	// Check arguments
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "volume id missing in request")
	}
	if len(req.GetNodeId()) == 0 {
		return status.Error(codes.InvalidArgument, "node id missing in request")
	}
	if req.GetVolumeCapability() == nil {
		return status.Error(codes.InvalidArgument, "volume capability missing in request")
	}
	return nil
}

// ControllerPublishVolume takes a volume, which is an kubevirt disk, and attaches it to a node, which is an kubevirt VM.
func (c *ControllerService) ControllerPublishVolume(
	ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if err := c.validateControllerPublishVolumeRequest(req); err != nil {
		return nil, err
	}

	dvName := req.GetVolumeId()

	// Get VM name from node ID which is a namespace/name
	_, vmName, err := cache.SplitMetaNamespaceKey(req.NodeId)
	if err != nil {
		klog.Error("failed getting VM Name for node ID " + req.NodeId)
		return nil, err
	}

	// Check if the volume is RWO, and if it is, check if its in a different Virtual Machine Instance.
	isRWX, err := hasRWXCapabiltyAccessMode(req.GetVolumeCapability().GetAccessMode())
	if err != nil {
		return nil, fmt.Errorf("error checking access mode: %w", err)
	}
	if !isRWX {
		alreadyAttached, err := c.IsVolumeAttachedToOtherVMI(ctx, dvName, c.infraClusterNamespace, vmName)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "failed to check if volume is already attached: %s", err)
		}
		if alreadyAttached {
			return nil, status.Errorf(codes.FailedPrecondition, ErrVolumeAttachedMessage)
		}
	}

	if _, err := c.virtClient.GetDataVolume(ctx, c.infraClusterNamespace, dvName); errors.IsNotFound(err) {
		return nil, status.Errorf(codes.NotFound, "volume %s not found", req.GetVolumeId())
	} else if err != nil {
		return nil, err
	}

	klog.V(3).Infof("Attaching DataVolume %s to Node ID %s", dvName, req.NodeId)

	_, err = c.virtClient.GetWorkloadManagingVirtualMachine(ctx, c.infraClusterNamespace, vmName)
	if err != nil {
		if !errors.IsNotFound(err) {
			return nil, err
		}
		return nil, status.Errorf(codes.NotFound, "vm %s not found", vmName)
	}

	// Determine serial number/string for the new disk
	serial := req.VolumeContext[serialParameter]

	// Determine BUS type
	bus := req.VolumeContext[busParameter]

	// Fast-path: nothing to do if the volume is already attached
	attached, err := c.virtClient.EnsureVolumeAvailableVM(ctx, c.infraClusterNamespace, vmName, dvName)
	if err != nil {
		return nil, err
	}
	if attached {
		klog.V(3).Infof("Volume %s already attached to VM %s - skipping hot-plug", dvName, vmName)
		return &csi.ControllerPublishVolumeResponse{}, nil
	}

	// hotplug DataVolume to VM
	klog.V(3).Infof("Start attaching DataVolume %s to VM %s. Volume name: %s. Serial: %s. Bus: %s", dvName, vmName, dvName, serial, bus)

	addVolumeOptions := &kubevirtv1.AddVolumeOptions{
		Name: dvName,
		Disk: &kubevirtv1.Disk{
			Serial: serial,
			DiskDevice: kubevirtv1.DiskDevice{
				Disk: &kubevirtv1.DiskTarget{
					Bus: kubevirtv1.DiskBus(bus),
				},
			},
		},
		VolumeSource: &kubevirtv1.HotplugVolumeSource{
			DataVolume: &kubevirtv1.DataVolumeSource{
				Name: dvName,
			},
		},
	}

	if err := wait.ExponentialBackoff(wait.Backoff{
		Duration: time.Second,
		Steps:    5,
		Factor:   2,
		Cap:      time.Second * 30,
	}, func() (bool, error) {
		if err := c.addVolumeToVm(ctx, dvName, vmName, addVolumeOptions); err != nil {
			klog.Infof("failed adding volume %s to VM %s, retrying, err: %v", dvName, vmName, err)
			return false, nil
		}
		return true, nil
	}); err != nil {
		return nil, err
	}

	// Ensure that the csi-attacher and csi-provisioner --timeout values are > the timeout specified here so we don't get
	// odd failures with detaching volumes.
	err = c.virtClient.EnsureVolumeAvailable(ctx, c.infraClusterNamespace, vmName, dvName, time.Minute*2)
	if err != nil {
		klog.Errorf("volume %s failed to be ready in time (2m) in VM %s, %v", dvName, vmName, err)
		return nil, err
	}

	klog.V(3).Infof("Successfully attached volume %s to VM %s", dvName, vmName)
	return &csi.ControllerPublishVolumeResponse{}, nil
}

func (c *ControllerService) isVolumeAttached(ctx context.Context, dvName, vmName string) (bool, error) {
	vm, err := c.virtClient.GetWorkloadManagingVirtualMachine(ctx, c.infraClusterNamespace, vmName)
	if err != nil {
		if !errors.IsNotFound(err) {
			return false, err
		}
		return false, status.Errorf(codes.NotFound, "vm %s not found", vmName)
	}
	for _, volume := range vm.Spec.Template.Spec.Volumes {
		if volume.DataVolume == nil {
			continue
		}
		if volume.DataVolume.Hotpluggable && volume.Name == dvName {
			return true, nil
		}
	}

	return false, nil
}

func (c *ControllerService) addVolumeToVm(ctx context.Context, dvName, vmName string, addVolumeOptions *kubevirtv1.AddVolumeOptions) error {
	volumeFound, err := c.isVolumeAttached(ctx, dvName, vmName)
	if err != nil {
		return err
	}
	if !volumeFound {
		err = c.virtClient.AddVolumeToVM(ctx, c.infraClusterNamespace, vmName, addVolumeOptions)
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *ControllerService) validateControllerUnpublishVolumeRequest(req *csi.ControllerUnpublishVolumeRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	// Check arguments
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "volume id missing in request")
	}
	if len(req.GetNodeId()) == 0 {
		return status.Error(codes.InvalidArgument, "node id missing in request")
	}
	return nil
}

// ControllerUnpublishVolume detaches the disk from the VM.
func (c *ControllerService) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	if err := c.validateControllerUnpublishVolumeRequest(req); err != nil {
		return nil, err
	}
	dvName := req.VolumeId
	klog.V(3).Infof("Detaching DataVolume %s from Node ID %s", dvName, req.NodeId)

	// Get VM name from node ID which is a namespace/name
	_, vmName, err := cache.SplitMetaNamespaceKey(req.NodeId)
	if err != nil {
		klog.Error("failed getting VM Name for node ID " + req.NodeId)
		return nil, err
	}
	// We do NOT short-circuit on "VM not found" anymore. The VMI (and its
	// hot-plug pod) can outlive the parent VM during a CAPI/CAPK teardown
	// race; returning success here used to leave orphan hot-plug pods
	// that hold the infra storage device exclusively attached to the source
	// host — blocking subsequent attachments. See kubevirt/csi-driver#83.
	attached, err := c.volumeStillAttached(ctx, vmName, dvName)
	if err != nil {
		return nil, err
	}
	if !attached {
		klog.V(3).Infof("Volume %s already detached from VM/VMI %s – skipping hot-unplug", dvName, vmName)
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}

	if err := wait.ExponentialBackoff(wait.Backoff{
		Duration: time.Second,
		Steps:    5,
		Factor:   2,
		Cap:      time.Second * 30,
	}, func() (bool, error) {
		if err := c.removeVolumeFromVm(ctx, dvName, vmName); err != nil {
			klog.Infof("failed removing volume %s from VM %s, err: %v", dvName, vmName, err)
			return false, nil
		}
		return true, nil
	}); err != nil {
		return nil, err
	}

	err = c.virtClient.EnsureVolumeRemoved(ctx, c.infraClusterNamespace, vmName, dvName, time.Minute*2)
	if err != nil {
		klog.Errorf("volume %s failed to be removed in time (2m) from VM %s, %v", dvName, vmName, err)
		return nil, err
	}

	klog.V(3).Infof("Successfully unpublished volume %s from VM %s", dvName, vmName)
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// volumeStillAttached returns true when the disk is still referenced by either
// the VM spec or the VMI hot-plug status. Both surfaces must be checked: the
// VM spec alone can lag the VMI status during a virt-api/virt-handler split,
// and the VM object itself can be gone while the VMI is still alive.
func (c *ControllerService) volumeStillAttached(ctx context.Context, vmName, dvName string) (bool, error) {
	vmGone := false
	_, err := c.virtClient.GetWorkloadManagingVirtualMachine(ctx, c.infraClusterNamespace, vmName)
	switch {
	case err == nil:
	case errors.IsNotFound(err):
		vmGone = true
	default:
		return false, err
	}

	if !vmGone {
		removedFromVM, err := c.virtClient.EnsureVolumeRemovedVM(ctx, c.infraClusterNamespace, vmName, dvName)
		if err != nil {
			return false, err
		}
		if !removedFromVM {
			return true, nil
		}
	}

	removedFromVMI, err := c.virtClient.EnsureVolumeRemovedVMI(ctx, c.infraClusterNamespace, vmName, dvName)
	if err != nil {
		return false, err
	}
	return !removedFromVMI, nil
}

func (c *ControllerService) removeVolumeFromVm(ctx context.Context, dvName, vmName string) error {
	vm, err := c.virtClient.GetWorkloadManagingVirtualMachine(ctx, c.infraClusterNamespace, vmName)
	if err != nil {
		if !errors.IsNotFound(err) {
			return err
		}
		// A typed Get returns an empty, non-nil object with NotFound.
		vm = nil
	}

	if vm != nil {
		removePossibleVM := false
		for _, volume := range vm.Spec.Template.Spec.Volumes {
			if volume.DataVolume == nil {
				continue
			}
			if volume.DataVolume.Hotpluggable && volume.Name == dvName {
				removePossibleVM = true
			}
		}
		if removePossibleVM {
			// Detach DataVolume from VM
			err = c.virtClient.RemoveVolumeFromVM(ctx, c.infraClusterNamespace, vmName, &kubevirtv1.RemoveVolumeOptions{Name: dvName})
			if err != nil {
				return err
			}
			// We're done
			return nil
		}
	}

	// VM is missing, or volume is no longer in VM.spec — check VMI status.
	// This handles two cases:
	//   1) Upgrade carry-over from versions that only hot-plugged at the VMI
	//      level (pre-VM-hotplug).
	//   2) VM teardown races where the VM object is deleted before the VMI
	//      finishes terminating; the hot-plug pod is still active and must
	//      be released to free the infra-side storage attachment.
	vmi, err := c.virtClient.GetVirtualMachine(ctx, c.infraClusterNamespace, vmName)
	if err != nil {
		if errors.IsNotFound(err) {
			// Both VM and VMI are gone — truly vacuous success.
			klog.V(3).Infof("VM and VMI %s/%s both gone, considering volume %s detached", c.infraClusterNamespace, vmName, dvName)
			return nil
		}
		return err
	}
	if !c.vmiHotplugFallback && ownedByVirtualMachine(vmi) {
		// Without the HotplugVolumes gate virt-api rejects removevolume on a
		// VM-owned VMI. Under DeclarativeHotplugVolumes virt-controller reconciles
		// VMI hotplug volumes against VM.spec, and the garbage collector deletes
		// the VMI with its VM, so the caller only waits for the VMI status to
		// catch up. A VMI orphaned from its VM falls through: virt-api accepts it.
		klog.V(3).Infof("Volume %s not in VM %s/%s spec, VMI hotplug fallback disabled", dvName, c.infraClusterNamespace, vmName)
		return nil
	}
	removePossibleVMI := false
	for _, volumeStatus := range vmi.Status.VolumeStatus {
		if volumeStatus.HotplugVolume != nil && volumeStatus.Name == dvName {
			removePossibleVMI = true
		}
	}
	if removePossibleVMI {
		// Detach DataVolume from VMI
		err = c.virtClient.RemoveVolumeFromVMI(ctx, c.infraClusterNamespace, vmName, &kubevirtv1.RemoveVolumeOptions{Name: dvName})
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *ControllerService) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	// Check arguments
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume ID not provided")
	}
	if len(req.VolumeCapabilities) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "volumeCapabilities not provided for %s", req.VolumeId)
	}
	klog.V(3).Info("Calling volume capabilities")
	for _, capability := range req.GetVolumeCapabilities() {
		if capability.GetMount() == nil {
			return nil, status.Error(codes.InvalidArgument, "mount type is undefined")
		}
	}
	dvName := req.GetVolumeId()
	klog.V(3).Infof("DataVolume name %s", dvName)
	if _, err := c.virtClient.GetDataVolume(ctx, c.infraClusterNamespace, dvName); errors.IsNotFound(err) {
		return nil, status.Errorf(codes.NotFound, "volume %s not found", req.GetVolumeId())
	} else if err != nil {
		return nil, err
	}

	klog.V(5).Infof("Returning capabilities %v", &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeContext:      req.GetVolumeContext(),
			VolumeCapabilities: req.GetVolumeCapabilities(),
			Parameters:         req.GetParameters(),
		},
	})
	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeContext:      req.GetVolumeContext(),
			VolumeCapabilities: req.GetVolumeCapabilities(),
			Parameters:         req.GetParameters(),
		},
	}, nil

}

// ListVolumes unimplemented
func (c *ControllerService) ListVolumes(context.Context, *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// GetCapacity unimplemented
func (c *ControllerService) GetCapacity(context.Context, *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (c *ControllerService) validateCreateSnapshotRequest(req *csi.CreateSnapshotRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	if len(req.GetName()) == 0 {
		return status.Error(codes.InvalidArgument, "name missing in request")
	}
	if len(req.GetSourceVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "source volume id missing in request")
	}
	return nil
}

func (c *ControllerService) verifySourceVolumeExists(ctx context.Context, volumeID string) (bool, error) {
	dv, err := c.virtClient.GetDataVolume(ctx, c.infraClusterNamespace, volumeID)
	if errors.IsNotFound(err) {
		return false, nil
	}
	return dv != nil, err
}

func (c *ControllerService) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	if err := c.validateCreateSnapshotRequest(req); err != nil {
		return nil, err
	}

	var response *csi.CreateSnapshotResponse
	if existingSnapshot, err := c.virtClient.GetVolumeSnapshot(ctx, c.infraClusterNamespace, req.GetName()); errors.IsNotFound(err) {
		if exists, err := c.verifySourceVolumeExists(ctx, req.GetSourceVolumeId()); err != nil {
			return nil, err
		} else if !exists {
			return nil, status.Errorf(codes.NotFound, "source volume %s not found", req.GetSourceVolumeId())
		}
		// Prepare parameters for the DataVolume
		snapshotClassName := req.Parameters[client.InfraSnapshotClassNameParameter]
		volumeSnapshot, err := c.virtClient.CreateVolumeSnapshot(ctx, c.infraClusterNamespace, req.GetName(), req.GetSourceVolumeId(), snapshotClassName)
		if err != nil {
			return nil, err
		}
		// Need to wait for the snapshot to be ready in the infra cluster so we can properly report the size
		// to the volume snapshot in the tenant cluster. Otherwise the restore size will be 0.
		if err := c.virtClient.EnsureSnapshotReady(ctx, c.infraClusterNamespace, volumeSnapshot.Name, time.Minute*2); err != nil {
			return nil, err
		}
		volumeSnapshot, err = c.virtClient.GetVolumeSnapshot(ctx, c.infraClusterNamespace, volumeSnapshot.Name)
		if err != nil {
			return nil, err
		}
		response = createSnapshotResponse(volumeSnapshot)
	} else if err != nil {
		return nil, err
	} else {
		if !snapshotSourceMatchesVolume(existingSnapshot, req.GetSourceVolumeId()) {
			return nil, status.Errorf(codes.AlreadyExists, "snapshot with the same name: %s but with different SourceVolumeId already exist", req.GetName())
		}
		response = createSnapshotResponse(existingSnapshot)
	}
	return response, nil
}

func snapshotSourceMatchesVolume(snapshot *snapshotv1.VolumeSnapshot, volumeID string) bool {
	return snapshot.Spec.Source.PersistentVolumeClaimName != nil && *snapshot.Spec.Source.PersistentVolumeClaimName == volumeID
}

func createCsiSnapshot(snapshot *snapshotv1.VolumeSnapshot) *csi.Snapshot {
	res := &csi.Snapshot{
		SnapshotId:     snapshot.Name,
		SourceVolumeId: *snapshot.Spec.Source.PersistentVolumeClaimName,
		CreationTime:   timestamppb.New(snapshot.GetCreationTimestamp().Time),
		ReadyToUse:     false,
	}
	if snapshot.Status != nil {
		if snapshot.Status.ReadyToUse != nil {
			res.ReadyToUse = *snapshot.Status.ReadyToUse
		}
		if snapshot.Status.RestoreSize != nil {
			res.SizeBytes = snapshot.Status.RestoreSize.Value()
		}
	}
	return res
}

func createSnapshotResponse(snapshot *snapshotv1.VolumeSnapshot) *csi.CreateSnapshotResponse {
	return &csi.CreateSnapshotResponse{
		Snapshot: createCsiSnapshot(snapshot),
	}
}

func (c *ControllerService) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	if len(req.GetSnapshotId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "snapshot id missing in request")
	}
	if err := c.virtClient.DeleteVolumeSnapshot(ctx, c.infraClusterNamespace, req.GetSnapshotId()); err != nil {
		return nil, err
	}
	return &csi.DeleteSnapshotResponse{}, nil
}

func (c *ControllerService) ListSnapshots(ctx context.Context, req *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}

	var items []snapshotv1.VolumeSnapshot

	if req.GetSnapshotId() != "" {
		if snapshot, err := c.virtClient.GetVolumeSnapshot(ctx, c.infraClusterNamespace, req.GetSnapshotId()); err != nil && !errors.IsNotFound(err) {
			return nil, err
		} else if snapshot != nil {
			items = append(items, *snapshot)
		}
	} else {
		snapshots, err := c.virtClient.ListVolumeSnapshots(ctx, c.infraClusterNamespace)
		if err != nil {
			return nil, err
		}
		if len(req.GetSourceVolumeId()) > 0 {
			// Search for the snapshot that matches the source volume id
			for _, snapshot := range snapshots.Items {
				if snapshotSourceMatchesVolume(&snapshot, req.GetSourceVolumeId()) {
					items = append(items, snapshot)
				}
			}
		} else {
			items = snapshots.Items
		}
	}

	if snapshotRes, err := createSnapshotResponseFromItems(req, items); err != nil {
		return nil, err
	} else {
		return snapshotRes, nil
	}
}

func createSnapshotResponseFromItems(req *csi.ListSnapshotsRequest, items []snapshotv1.VolumeSnapshot) (*csi.ListSnapshotsResponse, error) {
	snapshotRes := &csi.ListSnapshotsResponse{}
	if len(items) > 0 {
		snapshotRes.Entries = []*csi.ListSnapshotsResponse_Entry{}
		if req.StartingToken == "" || req.StartingToken == "0" {
			req.StartingToken = "1"
		}

		snapshotLength := int64(len(items))
		maxLength := int64(req.MaxEntries)
		if maxLength == 0 {
			maxLength = snapshotLength
		}
		start, err := strconv.ParseUint(req.StartingToken, 10, 32)
		if err != nil {
			return nil, err
		}
		start = start - 1
		end := int64(start) + maxLength

		if end > snapshotLength {
			end = snapshotLength
		}

		for _, val := range items[start:end] {
			snapshotRes.Entries = append(snapshotRes.Entries, &csi.ListSnapshotsResponse_Entry{
				Snapshot: createCsiSnapshot(&val),
			})
		}
		if end < snapshotLength-1 {
			snapshotRes.NextToken = strconv.FormatInt(end+1, 10)
		}
	}
	return snapshotRes, nil
}

// ControllerExpandVolume propagates an expansion request to the underlying infra volume (PVC on infra cluster)
func (c *ControllerService) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}
	capRange := req.GetCapacityRange()
	if capRange == nil {
		return nil, status.Error(codes.InvalidArgument, "Capacity range not provided")
	}
	newSize := capRange.GetRequiredBytes()
	isBlock := req.GetVolumeCapability().GetBlock() != nil

	err := c.virtClient.ExpandPersistentVolumeClaim(ctx, c.infraClusterNamespace, volumeID, newSize)
	if err != nil {
		if !errors.IsNotFound(err) {
			return nil, status.Errorf(codes.Internal, "Failed to expand PVC %s: %v", volumeID, err)
		}
		return nil, status.Errorf(codes.NotFound, "volume %s not found", volumeID)
	}

	err = c.virtClient.EnsureControllerResize(ctx, c.infraClusterNamespace, volumeID, time.Minute*2)
	if err != nil {
		klog.Errorf("controller resize for volume %s failed to be completed in time (2m) %v", volumeID, err)
		return nil, err
	}

	klog.V(3).Infof("Successfully resized backing volume %s", volumeID)

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes: newSize,
		// Expansion on node only required for filesystem volumes
		NodeExpansionRequired: !isBlock,
	}, nil
}

// ControllerGetCapabilities returns the driver's controller capabilities
func (c *ControllerService) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	caps := make([]*csi.ControllerServiceCapability, 0, len(controllerCaps))
	for _, capability := range controllerCaps {
		caps = append(
			caps,
			&csi.ControllerServiceCapability{
				Type: &csi.ControllerServiceCapability_Rpc{
					Rpc: &csi.ControllerServiceCapability_RPC{
						Type: capability,
					},
				},
			},
		)
	}
	return &csi.ControllerGetCapabilitiesResponse{Capabilities: caps}, nil
}

// ControllerGetVolume unimplemented
func (c *ControllerService) ControllerGetVolume(_ context.Context, _ *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// IsVolumeAttachedToOtherVMI checks if a PVC is actively
// used by any VirtualMachineInstance other than the current one.
//
// NOTE: This function uses vmi.Status.VolumeStatus as the source of truth for
// what is currently attached. It directly compares the volume name in the status
// with the target PVC name.
func (c *ControllerService) IsVolumeAttachedToOtherVMI(
	ctx context.Context,
	dvName string,
	infraNamespace string,
	currentVMIName string,
) (bool, error) {
	vmis, err := c.virtClient.ListVirtualMachines(ctx, infraNamespace)
	if err != nil {
		return false, fmt.Errorf("failed to list Virtual Machine Instances in namespace %s: %w", infraNamespace, err)
	}

	for _, vmi := range vmis {
		// Skip the VMI that the volume is intended for.
		if vmi.Name == currentVMIName {
			continue
		}

		// The source of truth is the VMI's status. We iterate through the volumes
		// that are reported as active in the status.
		for _, volumeStatus := range vmi.Status.VolumeStatus {
			// If the name in the status matches our PVC name, it means the volume
			// is actively attached to this other VMI.
			if volumeStatus.Name == dvName {
				klog.Infof(
					"CONFLICT: PVC %s/%s is in use by VMI %s/%s",
					infraNamespace, dvName, vmi.Namespace, vmi.Name,
				)
				return true, nil
			}
		}
	}

	return false, nil
}

// ownedByVirtualMachine mirrors the virt-api check that rejects VMI volume
// requests on a VM-owned VMI unless the HotplugVolumes gate is enabled.
func ownedByVirtualMachine(vmi *kubevirtv1.VirtualMachineInstance) bool {
	owner := v1.GetControllerOf(vmi)
	return owner != nil && owner.Kind == "VirtualMachine" && owner.APIVersion == kubevirtv1.SchemeGroupVersion.String()
}
