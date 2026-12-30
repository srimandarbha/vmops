package kube

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func TestBuildGuestfsJobBlockMode(t *testing.T) {
	job := BuildGuestfsJob(JobSpec{
		Name:       "vmfix-web-01-1",
		Namespace:  "app-prod",
		PVCName:    "web-01-boot",
		VolumeMode: corev1.PersistentVolumeBlock,
		Script:     "echo hi",
		UseKVM:     true,
		SecretName: "vmfix-pw-web-01-1",
		RPMPVCName: "qga-rpms",
	})

	c := job.Spec.Template.Spec.Containers[0]
	if len(c.VolumeDevices) != 1 || c.VolumeDevices[0].DevicePath != BlockDiskPath {
		t.Fatalf("expected block device at %s, got %+v", BlockDiskPath, c.VolumeDevices)
	}
	if _, ok := c.Resources.Limits[corev1.ResourceName("devices.kubevirt.io/kvm")]; !ok {
		t.Fatalf("expected KVM limit to be set")
	}
	if len(c.VolumeMounts) != 2 {
		t.Fatalf("expected secret + rpm volume mounts, got %+v", c.VolumeMounts)
	}
}

func TestBuildGuestfsJobFilesystemModeNoKVM(t *testing.T) {
	job := BuildGuestfsJob(JobSpec{
		Name:       "vmfix-web-02-1",
		Namespace:  "app-prod",
		PVCName:    "web-02-boot",
		VolumeMode: corev1.PersistentVolumeFilesystem,
		Script:     "echo hi",
		UseKVM:     false,
	})

	c := job.Spec.Template.Spec.Containers[0]
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].MountPath != FSDiskMountDir {
		t.Fatalf("expected filesystem mount at %s, got %+v", FSDiskMountDir, c.VolumeMounts)
	}
	if len(c.VolumeDevices) != 0 {
		t.Fatalf("did not expect volumeDevices in Filesystem mode")
	}
	if _, ok := c.Resources.Limits[corev1.ResourceName("devices.kubevirt.io/kvm")]; ok {
		t.Fatalf("did not expect KVM limit when UseKVM=false")
	}
}

func TestSanitizeNameMaxLength(t *testing.T) {
	got := SanitizeName("vmfix-snap", "this-is-a-very-long-virtual-machine-name-exceeding-k8s-limit-by-far", "123456")
	if len(got) > 63 {
		t.Fatalf("expected name <= 63 chars, got %d: %s", len(got), got)
	}
}

func TestBuildGuestfsJobPrivilegedAndServiceAccount(t *testing.T) {
	job := BuildGuestfsJob(JobSpec{
		Name:               "vmfix-sec",
		Namespace:          "app-prod",
		PVCName:            "boot-pvc",
		VolumeMode:         corev1.PersistentVolumeBlock,
		Script:             "echo ok",
		ServiceAccountName: "vmfix-sa",
		Privileged:         true,
	})
	ps := job.Spec.Template.Spec
	if ps.ServiceAccountName != "vmfix-sa" {
		t.Fatalf("expected ServiceAccountName vmfix-sa, got %q", ps.ServiceAccountName)
	}
	sc := ps.Containers[0].SecurityContext
	if sc == nil || sc.Privileged == nil || !*sc.Privileged {
		t.Fatalf("expected container privileged=true, got %+v", sc)
	}
}

func TestDeleteJobsByVMRefusesActiveJob(t *testing.T) {
	activeJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vmfix-web-01-active",
			Namespace: "app-prod",
			Labels:    map[string]string{LabelVMName: "web-01"},
		},
		Status: batchv1.JobStatus{Active: 1},
	}
	c := &Client{Core: kubefake.NewSimpleClientset(activeJob)}
	if err := c.DeleteJobsByVM(context.Background(), "app-prod", "web-01"); err == nil {
		t.Fatalf("expected error refusing to delete active job")
	}
}
