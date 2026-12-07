package kubevirt

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v6/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	k8sv1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	cdicli "kubevirt.io/csi-driver/pkg/generated/containerized-data-importer/client-go/clientset/versioned/fake"
	snapcli "kubevirt.io/csi-driver/pkg/generated/external-snapshotter/client-go/clientset/versioned"
	snapfake "kubevirt.io/csi-driver/pkg/generated/external-snapshotter/client-go/clientset/versioned/fake"
	"kubevirt.io/csi-driver/pkg/util"
)

const (
	defaultStorageClassName         = "default-storage-class"
	tenantStorageClassName          = "tenant-storage-class"
	storageClassName                = "test-storage-class"
	tenantVolumeSnapshotClassName   = "tenant-volume-snapshot-class"
	volumeSnapshotClassName         = "test-volume-snapshot-class"
	provisioner                     = "test-provisioner"
	nonMatchingProvisioner          = "non-matching-provisioner-snapshot-class"
	otherprovisioner                = "other-provisioner"
	otherVolumeSnapshotClassName    = "other-volume-snapshot-class"
	testVolumeName                  = "test-volume"
	testVolumeNameNotAllowed        = "test-volume-not-allowed"
	validDataVolume                 = "pvc-valid-data-volume"
	nolabelDataVolume               = "nolabel-data-volume"
	testClaimName                   = "pvc-valid-data-volume"
	testClaimName2                  = "pvc-valid-data-volume2"
	testClaimNameNotAllowed         = "pvc-valid-data-volume3"
	testClaimNameDefault            = "pvc-default-storage-class"
	testResizeClaimName             = "pvc-resize-test"
	testNamespace                   = "test-namespace"
	unboundTestClaimName            = "unbound-test-claim"
	snapshotClassNotFoundNoDefault  = "unable to determine volume snapshot class name for snapshot creation, and default not allowed"
	snapshotClassNotFound           = "unable to determine volume snapshot class name for snapshot creation, no valid snapshot classes found"
	snapshotClassNotFoundSuggestion = "volume snapshot class other-volume-snapshot-class is not compatible with PVC with storage class test-storage-class, valid snapshot classes for this pvc are [tenant-volume-snapshot-class]"
)

var _ = Describe("Client", func() {
	var (
		c *client
	)

	Context("volumes", func() {
		BeforeEach(func() {
			// Setup code before each test
			c = NewFakeClient()
			c = NewFakeCdiClient(c, createValidDataVolume(), createNoLabelDataVolume(), createWrongPrefixDataVolume())
		})

		DescribeTable("GetDataVolume should return the right thing", func(volumeName string, expectedErr error) {
			_, err := c.GetDataVolume(context.Background(), testNamespace, volumeName)
			if expectedErr != nil {
				Expect(err).To(Equal(expectedErr))
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("when the data volume exists", validDataVolume, nil),
			Entry("when the data volume exists, but no labels", nolabelDataVolume, ErrInvalidVolume),
			Entry("when the data volume exists, but no labels", testVolumeName, ErrInvalidVolume),
		)

		It("should return not exists if the data volume does not exist", func() {
			_, err := c.GetDataVolume(context.Background(), testNamespace, "notexist")
			Expect(err).To(HaveOccurred())
			Expect(errors.IsNotFound(err)).To(BeTrue())
		})

		It("DeleteDataVolume should not delete volumes if the right prefix doesn't exist", func() {
			err := c.DeleteDataVolume(context.Background(), testNamespace, testVolumeName)
			Expect(err).To(HaveOccurred())
			Expect(err).To(Equal(ErrInvalidVolume))
		})

		It("DeleteDataVolume return nil if volume doesn't exist", func() {
			err := c.DeleteDataVolume(context.Background(), testNamespace, "notexist")
			Expect(err).ToNot(HaveOccurred())
		})

		It("DeleteDataVolume should delete volumes if valid", func() {
			err := c.DeleteDataVolume(context.Background(), testNamespace, validDataVolume)
			Expect(err).ToNot(HaveOccurred())
		})

		It("Should create a volume if a valid volume is passed", func() {
			dataVolume := createValidDataVolume()
			dataVolume.Name = "pvc-test2"
			_, err := c.CreateDataVolume(context.Background(), testNamespace, dataVolume)
			Expect(err).ToNot(HaveOccurred())
		})

		It("Should not create a volume if an invalid volume name is passed", func() {
			dataVolume := createValidDataVolume()
			dataVolume.Name = "test"
			_, err := c.CreateDataVolume(context.Background(), testNamespace, dataVolume)
			Expect(err).To(Equal(ErrInvalidVolume))
		})
	})

	Context("resize", func() {
		BeforeEach(func() {
			c = NewFakeClient()
		})

		It("should complete when the PVC status capacity reaches the requested size", func() {
			claim := createResizePersistentVolumeClaim(resource.MustParse("2Gi"), resource.MustParse("2Gi"))
			addInfraObject(c, claim)

			Expect(c.EnsureControllerResize(context.Background(), testNamespace, testResizeClaimName, time.Second)).To(Succeed())
			Expect(persistentVolumeGetActions(c)).To(BeEmpty())
		})

		It("should complete when filesystem resize is pending for the requested size", func() {
			claim := createResizePersistentVolumeClaim(resource.MustParse("2Gi"), resource.MustParse("1Gi"))
			withResizeStatus(claim, resource.MustParse("2Gi"), k8sv1.ConditionTrue)
			addInfraObject(c, claim)

			Expect(c.EnsureControllerResize(context.Background(), testNamespace, testResizeClaimName, time.Second)).To(Succeed())
			Expect(persistentVolumeGetActions(c)).To(BeEmpty())
		})

		It("should not complete when filesystem resize is pending for an earlier size", func() {
			claim := createResizePersistentVolumeClaim(resource.MustParse("3Gi"), resource.MustParse("1Gi"))
			withResizeStatus(claim, resource.MustParse("2Gi"), k8sv1.ConditionTrue)
			addInfraObject(c, claim)

			Expect(c.EnsureControllerResize(context.Background(), testNamespace, testResizeClaimName, 10*time.Millisecond)).To(HaveOccurred())
			Expect(persistentVolumeGetActions(c)).To(BeEmpty())
		})

		It("should fail when the current controller resize reports an error condition", func() {
			claim := createResizePersistentVolumeClaim(resource.MustParse("2Gi"), resource.MustParse("1Gi"))
			withControllerResizeError(claim, resource.MustParse("2Gi"), "expansion is not supported")
			addInfraObject(c, claim)

			err := c.EnsureControllerResize(context.Background(), testNamespace, testResizeClaimName, 10*time.Millisecond)
			Expect(err).To(MatchError(ContainSubstring("controller resize failed: expansion is not supported")))
			Expect(persistentVolumeGetActions(c)).To(BeEmpty())
		})

		It("should fail when the current controller resize is infeasible", func() {
			claim := createResizePersistentVolumeClaim(resource.MustParse("2Gi"), resource.MustParse("1Gi"))
			withControllerResizeInfeasible(claim, resource.MustParse("2Gi"))
			addInfraObject(c, claim)

			err := c.EnsureControllerResize(context.Background(), testNamespace, testResizeClaimName, 10*time.Millisecond)
			Expect(err).To(MatchError(ContainSubstring("controller resize failed with status: ControllerResizeInfeasible")))
			Expect(persistentVolumeGetActions(c)).To(BeEmpty())
		})

		It("should not fail from a controller resize error for an earlier size", func() {
			claim := createResizePersistentVolumeClaim(resource.MustParse("3Gi"), resource.MustParse("1Gi"))
			withControllerResizeError(claim, resource.MustParse("2Gi"), "expansion is not supported")

			done, err := controllerResizeComplete(claim, resource.MustParse("3Gi"))
			Expect(done).To(BeFalse())
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("should not complete when filesystem resize is not pending", func(conditionStatus k8sv1.ConditionStatus) {
			claim := createResizePersistentVolumeClaim(resource.MustParse("2Gi"), resource.MustParse("1Gi"))
			withResizeStatus(claim, resource.MustParse("2Gi"), conditionStatus)
			addInfraObject(c, claim)

			Expect(c.EnsureControllerResize(context.Background(), testNamespace, testResizeClaimName, 10*time.Millisecond)).To(HaveOccurred())
			Expect(persistentVolumeGetActions(c)).To(BeEmpty())
		},
			Entry("when the condition is false", k8sv1.ConditionFalse),
			Entry("when the condition is unknown", k8sv1.ConditionUnknown),
		)

		It("should time out when controller resize is not complete", func() {
			claim := createResizePersistentVolumeClaim(resource.MustParse("2Gi"), resource.MustParse("1Gi"))
			addInfraObject(c, claim)

			Expect(c.EnsureControllerResize(context.Background(), testNamespace, testResizeClaimName, 10*time.Millisecond)).To(HaveOccurred())
			Expect(persistentVolumeGetActions(c)).To(BeEmpty())
		})

		It("should complete after a subsequent PVC read reports the resized status", func() {
			incomplete := createResizePersistentVolumeClaim(resource.MustParse("2Gi"), resource.MustParse("1Gi"))
			complete := createResizePersistentVolumeClaim(resource.MustParse("2Gi"), resource.MustParse("2Gi"))
			addInfraObject(c, incomplete)

			var callCount int32
			fakeClient := c.infraKubernetesClient.(*k8sfake.Clientset)
			fakeClient.PrependReactor("get", "persistentvolumeclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if atomic.AddInt32(&callCount, 1) == 1 {
					return true, incomplete, nil
				}
				return true, complete, nil
			})

			Expect(c.EnsureControllerResize(context.Background(), testNamespace, testResizeClaimName, 1100*time.Millisecond)).To(Succeed())
			Expect(atomic.LoadInt32(&callCount)).To(BeNumerically(">=", 2))
			Expect(persistentVolumeGetActions(c)).To(BeEmpty())
		})
	})

	Context("Snapshot class", func() {
		BeforeEach(func() {
			// Setup code before each test
			c = NewFakeClient()
		})

		It("storage class from claim should return a storage class name", func() {
			storageClassName, err := c.getStorageClassNameFromClaimName(context.TODO(), testNamespace, testClaimName)
			Expect(err).ToNot(HaveOccurred())
			Expect(storageClassName).To(Equal(storageClassName))
		})

		It("storage class from claim should return error if getting claim name returns an error", func() {
			volumeName, err := c.getStorageClassNameFromClaimName(context.TODO(), testNamespace, "invalid")
			Expect(err).To(HaveOccurred())
			Expect(volumeName).To(Equal(""))
		})

		It("snapshot class from claim name should return error if claim has nil storage class, and not allow default", func() {
			c.storageClassEnforcement.AllowDefault = false
			volumeName, err := c.getSnapshotClassNameFromVolumeClaimName(context.TODO(), testNamespace, testClaimNameDefault, volumeSnapshotClassName)
			Expect(err).To(HaveOccurred())
			Expect(volumeName).To(Equal(""))
		})

		DescribeTable("should return snapshot class from claim or error", func(claimName, namespace, snapshotClassName, resultSnapshotClassName string, expectedError bool) {
			c.storageClassEnforcement = createDefaultStorageClassEnforcement()
			mapping, err := c.buildStorageClassSnapshotClassMapping(c.tenantSnapClient, c.storageClassEnforcement.StorageSnapshotMapping)
			Expect(err).ToNot(HaveOccurred())
			c.infraTenantStorageSnapshotMapping = mapping
			res, err := c.getSnapshotClassNameFromVolumeClaimName(context.TODO(), namespace, claimName, snapshotClassName)
			if expectedError {
				Expect(err).To(HaveOccurred())
				Expect(res).To(Equal(""))
			} else {
				Expect(err).ToNot(HaveOccurred())
				Expect(res).To(Equal(resultSnapshotClassName))
			}
		},
			Entry("should return snapshot class", testClaimName, testNamespace, volumeSnapshotClassName, volumeSnapshotClassName, false),
			Entry("should return error when claim is invalid", "invalid", testNamespace, volumeSnapshotClassName, "", true),
		)

		It("should return error if the storage class is not allowed", func() {
			c.storageClassEnforcement = createDefaultStorageClassEnforcement()
			res, err := c.getSnapshotClassNameFromVolumeClaimName(context.TODO(), testNamespace, testClaimNameNotAllowed, volumeSnapshotClassName)
			Expect(err).To(HaveOccurred())
			Expect(res).To(Equal(""))
			Expect(err.Error()).To(ContainSubstring(snapshotClassNotFound))
		})

		It("should return blank without error if default is allowed", func() {
			c.storageClassEnforcement = createAllowDefaultStorageClassEnforcement()
			res, err := c.getSnapshotClassNameFromVolumeClaimName(context.TODO(), testNamespace, testClaimNameNotAllowed, volumeSnapshotClassName)
			Expect(err).ToNot(HaveOccurred())
			Expect(res).To(Equal(""))
		})

		It("should return not error if the storage class is not allowed, but allowAll is true", func() {
			c.storageClassEnforcement.AllowAll = true
			c.storageClassEnforcement.AllowList = nil
			_, err := c.getSnapshotClassNameFromVolumeClaimName(context.TODO(), testNamespace, testClaimName, volumeSnapshotClassName)
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("Snapshot operators", func() {
		BeforeEach(func() {
			// Setup code before each test
			c = NewFakeCdiClient(NewFakeClient(), createValidDataVolume())
		})

		It("should return error if the volume snapshot class is not found", func() {
			c.storageClassEnforcement.AllowDefault = false
			s, err := c.CreateVolumeSnapshot(context.TODO(), testNamespace, "snap", validDataVolume, "non-existing-snapshot-class")
			Expect(err).To(HaveOccurred())
			Expect(s).To(BeNil())
			Expect(err.Error()).To(ContainSubstring(snapshotClassNotFound))
		})

		It("should return error if the volume snapshot class is not found, and passed in value is empty, and allowDefault = false", func() {
			c.storageClassEnforcement.AllowDefault = false
			s, err := c.CreateVolumeSnapshot(context.TODO(), testNamespace, "snap", validDataVolume, "")
			Expect(err).To(HaveOccurred())
			Expect(s).To(BeNil())
			Expect(err.Error()).To(ContainSubstring(snapshotClassNotFound))
		})

		It("should return nil with snapshot if the volume snapshot class is not found, and passed in value is empty, and allowDefault = true", func() {
			c.storageClassEnforcement.AllowDefault = true
			s, err := c.CreateVolumeSnapshot(context.TODO(), testNamespace, "snap", validDataVolume, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(s).ToNot(BeNil())
			Expect(s.Spec.VolumeSnapshotClassName).To(BeNil())
		})

		It("should return error if the DV is not found", func() {
			s, err := c.CreateVolumeSnapshot(context.TODO(), testNamespace, "snap", "invalid", volumeSnapshotClassName)
			Expect(err).To(HaveOccurred())
			Expect(s).To(BeNil())
			Expect(err.Error()).To(ContainSubstring("not found"))
		})

		It("should delete volumesnapshot if it exists and it valid", func() {
			c.storageClassEnforcement = createDefaultStorageClassEnforcement()
			mapping, err := c.buildStorageClassSnapshotClassMapping(c.tenantSnapClient, c.storageClassEnforcement.StorageSnapshotMapping)
			Expect(err).ToNot(HaveOccurred())
			c.infraTenantStorageSnapshotMapping = mapping
			s, err := c.CreateVolumeSnapshot(context.TODO(), testNamespace, "snap", validDataVolume, volumeSnapshotClassName)
			Expect(err).ToNot(HaveOccurred())
			Expect(s.Name).To(Equal("snap"))
			err = c.DeleteVolumeSnapshot(context.TODO(), s.GetNamespace(), s.GetName())
			Expect(err).ToNot(HaveOccurred())
		})

		It("should return nil if the volumesnapshot is not found", func() {
			err := c.DeleteVolumeSnapshot(context.TODO(), testNamespace, "notfound")
			Expect(err).ToNot(HaveOccurred())
		})

		It("should return error if get volume returns an error", func() {
			c.storageClassEnforcement = createDefaultStorageClassEnforcement()
			mapping, err := c.buildStorageClassSnapshotClassMapping(c.tenantSnapClient, c.storageClassEnforcement.StorageSnapshotMapping)
			Expect(err).ToNot(HaveOccurred())
			c.infraTenantStorageSnapshotMapping = mapping
			s, err := c.CreateVolumeSnapshot(context.TODO(), testNamespace, "snap", validDataVolume, volumeSnapshotClassName)
			Expect(err).ToNot(HaveOccurred())
			Expect(s.Name).To(Equal("snap"))
			c.infraLabelMap = map[string]string{"test": "test2"}
			err = c.DeleteVolumeSnapshot(context.TODO(), s.GetNamespace(), s.GetName())
			Expect(err).To(Equal(ErrInvalidSnapshot))
		})

		It("should properly list snapshots", func() {
			c.storageClassEnforcement = createDefaultStorageClassEnforcement()
			mapping, err := c.buildStorageClassSnapshotClassMapping(c.tenantSnapClient, c.storageClassEnforcement.StorageSnapshotMapping)
			Expect(err).ToNot(HaveOccurred())
			c.infraTenantStorageSnapshotMapping = mapping
			s, err := c.CreateVolumeSnapshot(context.TODO(), testNamespace, "snap", validDataVolume, volumeSnapshotClassName)
			Expect(err).ToNot(HaveOccurred())
			Expect(s.Name).To(Equal("snap"))
			l, err := c.ListVolumeSnapshots(context.TODO(), testNamespace)
			Expect(err).ToNot(HaveOccurred())
			Expect(l.Items).To(HaveLen(1))
			By("Changing the valid labels, we should now not get results")
			c.infraLabelMap = map[string]string{"test2": "test"}
			l, err = c.ListVolumeSnapshots(context.TODO(), testNamespace)
			Expect(err).ToNot(HaveOccurred())
			Expect(l.Items).To(BeEmpty())
		})
	})

	Context("Storage class enforcement", func() {
		BeforeEach(func() {
			// Setup code before each test
			c = NewFakeClient()
		})

		DescribeTable("should properly determine snapshot class from storage class", func(snapshotClassName, claimName string, enforcement util.StorageClassEnforcement, tenantSnapClient snapcli.Interface, expected, expectedError string) {
			c.storageClassEnforcement = enforcement
			c.tenantSnapClient = tenantSnapClient
			mapping, err := c.buildStorageClassSnapshotClassMapping(tenantSnapClient, c.storageClassEnforcement.StorageSnapshotMapping)
			Expect(err).ToNot(HaveOccurred())
			c.infraTenantStorageSnapshotMapping = mapping
			res, err := c.getSnapshotClassNameFromVolumeClaimName(context.TODO(), testNamespace, claimName, snapshotClassName)
			if expectedError != "" {
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(expectedError))
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
			Expect(res).To(Equal(expected))
		},
			Entry("should return snapshot class if storage class is in allowedList",
				volumeSnapshotClassName,
				testClaimName,
				createDefaultStorageClassEnforcement(),
				snapfake.NewSimpleClientset(),
				volumeSnapshotClassName,
				""),
			Entry("should return blank if storage class is not in allowedList",
				volumeSnapshotClassName,
				testClaimNameNotAllowed,
				createDefaultStorageClassEnforcement(),
				snapfake.NewSimpleClientset(),
				"",
				snapshotClassNotFound),
			Entry("should return blank and no error if AllowDefault but not in allowedList",
				volumeSnapshotClassName,
				testClaimNameDefault,
				createAllowDefaultStorageClassEnforcement(),
				snapfake.NewSimpleClientset(),
				"",
				""),
			Entry("should return error if not in allowedList",
				volumeSnapshotClassName,
				testClaimNameDefault,
				createDefaultStorageClassEnforcement(),
				snapfake.NewSimpleClientset(),
				"",
				snapshotClassNotFoundNoDefault),
			Entry("should return error with suggestion if not in allowedList, but valid snapshot classes exist",
				otherVolumeSnapshotClassName,
				testClaimName,
				createDefaultStorageClassEnforcement(),
				snapfake.NewSimpleClientset(createTenantVolumeSnapshotClass(tenantVolumeSnapshotClassName, "csi.kubevirt.io", volumeSnapshotClassName), createVolumeSnapshotClass("no-parameter", "ceph.csi.io", false)),
				"",
				snapshotClassNotFoundSuggestion),
		)
	})

})

func NewFakeCdiClient(c *client, objects ...runtime.Object) *client {
	fakeCdiClient := cdicli.NewSimpleClientset(objects...)
	c.cdiClient = fakeCdiClient
	return c
}

func NewFakeClient() *client {
	storageClass := createStorageClass(storageClassName, provisioner, false)
	defaultStorageClass := createStorageClass(defaultStorageClassName, provisioner, true)
	testVolume := createPersistentVolume(testVolumeName, storageClassName)
	testVolumeNotAllowed := createPersistentVolume(testVolumeNameNotAllowed, "not-allowed-storage-class")
	testClaim := createPersistentVolumeClaim(testClaimName, testVolumeName, ptr.To[string](storageClassName))
	testClaim2 := createPersistentVolumeClaim(testClaimName2, "testVolumeName2", ptr.To[string](storageClassName))
	testClaim3 := createPersistentVolumeClaim(testClaimNameNotAllowed, testVolumeNameNotAllowed, ptr.To[string]("not-allowed-storage-class"))
	testClaimDefault := createPersistentVolumeClaim(testClaimNameDefault, testVolumeName, nil)
	unboundClaim := &k8sv1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      unboundTestClaimName,
			Namespace: testNamespace,
		},
		Spec: k8sv1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To[string](storageClassName),
		},
	}
	fakeK8sClient := k8sfake.NewSimpleClientset(storageClass, defaultStorageClass, testVolume,
		testVolumeNotAllowed, testClaim, testClaim2, testClaim3, unboundClaim, testClaimDefault)

	fakeTenantK8sClient := k8sfake.NewSimpleClientset(createTenantStorageClass(tenantStorageClassName, "csi.kubevirt.io", storageClassName), createStorageClass("no-parameter-storage-class", "test.io", false))
	fakeSnapClient := snapfake.NewSimpleClientset(
		createVolumeSnapshotClass(volumeSnapshotClassName, provisioner, false),
		createVolumeSnapshotClass(nonMatchingProvisioner, otherprovisioner, false),
		createVolumeSnapshotClass(otherVolumeSnapshotClassName, provisioner, true),
	)
	result := &client{
		infraKubernetesClient:  fakeK8sClient,
		tenantKubernetesClient: fakeTenantK8sClient,
		infraSnapClient:        fakeSnapClient,
		tenantSnapClient:       snapfake.NewSimpleClientset(),
		infraLabelMap:          map[string]string{"test": "test"},
		volumePrefix:           "pvc-",
		storageClassEnforcement: util.StorageClassEnforcement{
			AllowList:    []string{storageClassName},
			AllowAll:     false,
			AllowDefault: true,
		},
	}
	return result
}

func createVolumeSnapshotClass(name, provisioner string, isDefault bool) *snapshotv1.VolumeSnapshotClass {
	res := &snapshotv1.VolumeSnapshotClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Driver: provisioner,
	}
	if isDefault {
		res.Annotations = map[string]string{
			"snapshot.storage.kubernetes.io/is-default-class": "true",
		}
	}
	return res
}

func createTenantVolumeSnapshotClass(name, provisioner, infraSnapshotClassName string) *snapshotv1.VolumeSnapshotClass {
	res := &snapshotv1.VolumeSnapshotClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Driver: provisioner,
		Parameters: map[string]string{
			InfraSnapshotClassNameParameter: infraSnapshotClassName,
		},
	}
	return res
}

func createPersistentVolume(name, storageClassName string) *k8sv1.PersistentVolume {
	return &k8sv1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: k8sv1.PersistentVolumeSpec{
			StorageClassName: storageClassName,
		},
	}
}

func createPersistentVolumeClaim(name, volumeName string, storageClassName *string) *k8sv1.PersistentVolumeClaim {
	pvc := &k8sv1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			Labels:    map[string]string{"test": "test"},
		},
		Spec: k8sv1.PersistentVolumeClaimSpec{
			VolumeName: volumeName,
		},
	}
	if storageClassName != nil {
		pvc.Spec.StorageClassName = storageClassName
	}
	return pvc
}

func createResizePersistentVolumeClaim(requestedSize, statusSize resource.Quantity) *k8sv1.PersistentVolumeClaim {
	return &k8sv1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testResizeClaimName,
			Namespace: testNamespace,
			Labels:    map[string]string{"test": "test"},
		},
		Spec: k8sv1.PersistentVolumeClaimSpec{
			VolumeName: testVolumeName,
			Resources: k8sv1.VolumeResourceRequirements{
				Requests: k8sv1.ResourceList{
					k8sv1.ResourceStorage: requestedSize,
				},
			},
		},
		Status: k8sv1.PersistentVolumeClaimStatus{
			Capacity: k8sv1.ResourceList{
				k8sv1.ResourceStorage: statusSize,
			},
		},
	}
}

func withResizeStatus(claim *k8sv1.PersistentVolumeClaim, allocatedSize resource.Quantity, conditionStatus k8sv1.ConditionStatus) *k8sv1.PersistentVolumeClaim {
	claim.Status.AllocatedResources = k8sv1.ResourceList{
		k8sv1.ResourceStorage: allocatedSize,
	}
	claim.Status.Conditions = []k8sv1.PersistentVolumeClaimCondition{{
		Type:   k8sv1.PersistentVolumeClaimFileSystemResizePending,
		Status: conditionStatus,
	}}
	return claim
}

func withControllerResizeError(claim *k8sv1.PersistentVolumeClaim, allocatedSize resource.Quantity, message string) *k8sv1.PersistentVolumeClaim {
	claim.Status.AllocatedResources = k8sv1.ResourceList{
		k8sv1.ResourceStorage: allocatedSize,
	}
	claim.Status.Conditions = []k8sv1.PersistentVolumeClaimCondition{{
		Type:    k8sv1.PersistentVolumeClaimControllerResizeError,
		Status:  k8sv1.ConditionTrue,
		Message: message,
	}}
	return claim
}

func withControllerResizeInfeasible(claim *k8sv1.PersistentVolumeClaim, allocatedSize resource.Quantity) *k8sv1.PersistentVolumeClaim {
	claim.Status.AllocatedResources = k8sv1.ResourceList{
		k8sv1.ResourceStorage: allocatedSize,
	}
	claim.Status.AllocatedResourceStatuses = map[k8sv1.ResourceName]k8sv1.ClaimResourceStatus{
		k8sv1.ResourceStorage: k8sv1.PersistentVolumeClaimControllerResizeInfeasible,
	}
	return claim
}

func persistentVolumeGetActions(c *client) []k8stesting.Action {
	var actions []k8stesting.Action
	fakeClient, ok := c.infraKubernetesClient.(*k8sfake.Clientset)
	if !ok {
		return nil
	}
	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "get" && action.GetResource().Resource == "persistentvolumes" {
			actions = append(actions, action)
		}
	}
	return actions
}

func addInfraObject(c *client, object runtime.Object) {
	fakeClient, ok := c.infraKubernetesClient.(*k8sfake.Clientset)
	Expect(ok).To(BeTrue())
	Expect(fakeClient.Tracker().Add(object)).To(Succeed())
}

func createStorageClass(name, provisioner string, isDefault bool) *storagev1.StorageClass {
	res := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Provisioner: provisioner,
	}
	if isDefault {
		res.Annotations = map[string]string{
			"storageclass.kubernetes.io/is-default-class": "true",
		}
	}
	return res
}

func createTenantStorageClass(name, provisioner, infraStorageClassName string) *storagev1.StorageClass {
	res := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Provisioner: provisioner,
		Parameters: map[string]string{
			InfraStorageClassNameParameter: infraStorageClassName,
		},
	}
	return res
}

func createDataVolume(name string, labels map[string]string) *cdiv1.DataVolume {
	return &cdiv1.DataVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			Labels:    labels,
		},
		Spec: cdiv1.DataVolumeSpec{},
	}
}

func createValidDataVolume() *cdiv1.DataVolume {
	return createDataVolume(validDataVolume, map[string]string{"test": "test"})
}

func createNoLabelDataVolume() *cdiv1.DataVolume {
	return createDataVolume(nolabelDataVolume, nil)
}

func createWrongPrefixDataVolume() *cdiv1.DataVolume {
	return createDataVolume(testVolumeName, map[string]string{"test": "test"})
}

func createDefaultStorageClassEnforcement() util.StorageClassEnforcement {
	return util.StorageClassEnforcement{
		AllowList: []string{storageClassName},
		AllowAll:  false,
		StorageSnapshotMapping: []util.StorageSnapshotMapping{
			{
				StorageClasses: []string{
					storageClassName,
				},
				VolumeSnapshotClasses: []string{
					volumeSnapshotClassName,
				},
			},
		},
	}
}

func createAllowDefaultStorageClassEnforcement() util.StorageClassEnforcement {
	return util.StorageClassEnforcement{
		AllowAll:     false,
		AllowDefault: true,
	}
}

// --- WaitForDataVolumeProvisionable tests ---

const (
	provTestDVName    = "pvc-prov-test"
	provTestNamespace = testNamespace
	provTestTimeout   = 2 * time.Second
)

func createProvTestDV(phase cdiv1.DataVolumePhase, conditions []cdiv1.DataVolumeCondition) *cdiv1.DataVolume {
	return &cdiv1.DataVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:      provTestDVName,
			Namespace: provTestNamespace,
			Labels:    map[string]string{"test": "test"},
		},
		Status: cdiv1.DataVolumeStatus{
			Phase:      phase,
			Conditions: conditions,
		},
	}
}

func newProvTestClient(objects ...runtime.Object) *client {
	c := NewFakeClient()
	c = NewFakeCdiClient(c, objects...)
	return c
}

var _ = Describe("WaitForDataVolumeProvisionable", func() {
	DescribeTable("returns nil for provisionable phases",
		func(phase cdiv1.DataVolumePhase) {
			dv := createProvTestDV(phase, nil)
			c := newProvTestClient(dv)

			err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, provTestTimeout)
			Expect(err).ToNot(HaveOccurred())
		},
		Entry("WaitForFirstConsumer", cdiv1.WaitForFirstConsumer),
		Entry("PendingPopulation", cdiv1.PendingPopulation),
		Entry("PVCBound", cdiv1.PVCBound),
		Entry("Succeeded", cdiv1.Succeeded),
	)

	// The timeout also returns nil, so only the number of Gets shows that the phase ended the wait.
	It("stops at the first Get when the DataVolume is PendingPopulation", func() {
		dv := createProvTestDV(cdiv1.PendingPopulation, nil)
		c := newProvTestClient(dv)

		var callCount int32
		fakeCdi := c.cdiClient.(*cdicli.Clientset)
		fakeCdi.PrependReactor("get", "datavolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
			atomic.AddInt32(&callCount, 1)
			return false, nil, nil
		})

		err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, provTestTimeout)
		Expect(err).ToNot(HaveOccurred())
		Expect(atomic.LoadInt32(&callCount)).To(Equal(int32(1)))
	})

	It("returns nil when the timeout expires during a Get", func() {
		dv := createProvTestDV(cdiv1.Pending, nil)
		c := newProvTestClient(dv)

		fakeCdi := c.cdiClient.(*cdicli.Clientset)
		fakeCdi.PrependReactor("get", "datavolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
			// client-go's rate limiter fails this way when the request context expires while it waits.
			time.Sleep(700 * time.Millisecond)
			return true, nil, fmt.Errorf("client rate limiter Wait returned an error: %w", context.DeadlineExceeded)
		})

		err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, 500*time.Millisecond)
		Expect(err).ToNot(HaveOccurred())
	})

	It("returns codes.Internal when a Get fails before the timeout", func() {
		dv := createProvTestDV(cdiv1.Pending, nil)
		c := newProvTestClient(dv)

		fakeCdi := c.cdiClient.(*cdicli.Clientset)
		fakeCdi.PrependReactor("get", "datavolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.NewInternalError(fmt.Errorf("etcd unavailable"))
		})

		err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, provTestTimeout)
		Expect(err).To(HaveOccurred())
		s, ok := status.FromError(err)
		Expect(ok).To(BeTrue())
		Expect(s.Code()).To(Equal(codes.Internal))
		Expect(s.Message()).To(ContainSubstring("error checking DataVolume"))
	})

	It("returns codes.Internal when DataVolume is in Failed phase", func() {
		dv := createProvTestDV(cdiv1.Failed, []cdiv1.DataVolumeCondition{
			{
				Type:    cdiv1.DataVolumeBound,
				Status:  k8sv1.ConditionFalse,
				Reason:  "some-reason",
				Message: "something went wrong",
			},
		})
		c := newProvTestClient(dv)

		err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, provTestTimeout)
		Expect(err).To(HaveOccurred())
		s, ok := status.FromError(err)
		Expect(ok).To(BeTrue())
		Expect(s.Code()).To(Equal(codes.Internal))
		Expect(s.Message()).To(ContainSubstring("failed to provision"))
		Expect(s.Message()).To(ContainSubstring("something went wrong"))
	})

	It("returns codes.ResourceExhausted when DataVolumeBound has ErrExceededQuota", func() {
		dv := createProvTestDV(cdiv1.Pending, []cdiv1.DataVolumeCondition{
			{
				Type:    cdiv1.DataVolumeBound,
				Status:  k8sv1.ConditionFalse,
				Reason:  "ErrExceededQuota",
				Message: "exceeded quota: test-quota",
			},
		})
		c := newProvTestClient(dv)

		err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, provTestTimeout)
		Expect(err).To(HaveOccurred())
		s, ok := status.FromError(err)
		Expect(ok).To(BeTrue())
		Expect(s.Code()).To(Equal(codes.ResourceExhausted))
		Expect(s.Message()).To(ContainSubstring("quota exceeded"))
	})

	It("returns codes.Internal when DataVolumeBound has ErrClaimNotValid", func() {
		dv := createProvTestDV(cdiv1.Pending, []cdiv1.DataVolumeCondition{
			{
				Type:    cdiv1.DataVolumeBound,
				Status:  k8sv1.ConditionFalse,
				Reason:  "ErrClaimNotValid",
				Message: "missing access mode",
			},
		})
		c := newProvTestClient(dv)

		err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, provTestTimeout)
		Expect(err).To(HaveOccurred())
		s, ok := status.FromError(err)
		Expect(ok).To(BeTrue())
		Expect(s.Code()).To(Equal(codes.Internal))
		Expect(s.Message()).To(ContainSubstring("ErrClaimNotValid"))
		Expect(s.Message()).To(ContainSubstring("missing access mode"))
	})

	It("keeps polling when DV is not found then resolves", func() {
		dv := createProvTestDV(cdiv1.WaitForFirstConsumer, nil)
		c := newProvTestClient(dv)

		var callCount int32
		fakeCdi := c.cdiClient.(*cdicli.Clientset)
		fakeCdi.PrependReactor("get", "datavolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
			n := atomic.AddInt32(&callCount, 1)
			if n == 1 {
				return true, nil, errors.NewNotFound(
					cdiv1.Resource("datavolumes"), provTestDVName)
			}
			return false, nil, nil
		})

		err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, provTestTimeout)
		Expect(err).ToNot(HaveOccurred())
		Expect(atomic.LoadInt32(&callCount)).To(BeNumerically(">=", 2))
	})

	It("returns nil on timeout with transient state (Pending)", func() {
		dv := createProvTestDV(cdiv1.Pending, []cdiv1.DataVolumeCondition{
			{
				Type:   cdiv1.DataVolumeBound,
				Status: k8sv1.ConditionFalse,
				Reason: "Pending",
			},
		})
		c := newProvTestClient(dv)

		err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, 500*time.Millisecond)
		Expect(err).ToNot(HaveOccurred())
	})

	It("treats Bound condition with ConditionTrue as transient (keeps polling)", func() {
		dv := createProvTestDV(cdiv1.Pending, []cdiv1.DataVolumeCondition{
			{
				Type:    cdiv1.DataVolumeBound,
				Status:  k8sv1.ConditionTrue,
				Reason:  "ErrExceededQuota",
				Message: "should be ignored because Status is True",
			},
		})
		c := newProvTestClient(dv)

		err := c.WaitForDataVolumeProvisionable(context.Background(), provTestNamespace, provTestDVName, 500*time.Millisecond)
		Expect(err).ToNot(HaveOccurred())
	})
})

var _ = Describe("dataVolumeFailureMessage", func() {
	It("returns DataVolumeBound condition message first", func() {
		dv := createProvTestDV(cdiv1.Failed, []cdiv1.DataVolumeCondition{
			{
				Type:    cdiv1.DataVolumeRunning,
				Status:  k8sv1.ConditionFalse,
				Message: "running condition message",
			},
			{
				Type:    cdiv1.DataVolumeBound,
				Status:  k8sv1.ConditionFalse,
				Message: "bound condition message",
			},
		})
		Expect(dataVolumeFailureMessage(dv)).To(Equal("bound condition message"))
	})

	It("falls back to any condition message when Bound has none", func() {
		dv := createProvTestDV(cdiv1.Failed, []cdiv1.DataVolumeCondition{
			{
				Type:    cdiv1.DataVolumeRunning,
				Status:  k8sv1.ConditionFalse,
				Message: "running condition message",
			},
			{
				Type:   cdiv1.DataVolumeBound,
				Status: k8sv1.ConditionFalse,
			},
		})
		Expect(dataVolumeFailureMessage(dv)).To(Equal("running condition message"))
	})

	It("falls back to phase name when no conditions have messages", func() {
		dv := createProvTestDV(cdiv1.Failed, []cdiv1.DataVolumeCondition{
			{
				Type:   cdiv1.DataVolumeBound,
				Status: k8sv1.ConditionFalse,
			},
		})
		Expect(dataVolumeFailureMessage(dv)).To(Equal("Failed"))
	})

	It("falls back to phase name when no conditions exist", func() {
		dv := createProvTestDV(cdiv1.Failed, nil)
		Expect(dataVolumeFailureMessage(dv)).To(Equal("Failed"))
	})
})
