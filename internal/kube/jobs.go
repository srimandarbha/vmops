package kube

import (
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	DefaultGuestfsImage = "registry.redhat.io/container-native-virtualization/libguestfs-tools-rhel9:latest"
	BlockDiskPath       = "/dev/vda"
	FSDiskMountDir      = "/disks"
	FSDiskPath          = "/disks/disk.img"
)

// JobSpec holds parameters for building a libguestfs-tools Job.
type JobSpec struct {
	Name            string
	Namespace       string
	PVCName         string
	VolumeMode      corev1.PersistentVolumeMode
	Image           string
	Script          string
	UseKVM          bool
	SecretName      string // optional: mounts key "rootpw" at /secret/rootpw
	RPMPVCName      string // optional: mounts at /qga-rpms
	BackoffLimit       int32
	TTLAfterSeconds    int32
	VMNameLabel        string // optional: vmfix.vmops.io/vm=<vmName> for retry cleanup
	PlanHashLabel      string // optional: vmfix.vmops.io/plan-hash=<short>
	ServiceAccountName string // optional: custom ServiceAccount for SCC permissions
	Privileged         bool   // optional: set securityContext.privileged=true when required by SCC/KVM
}

// DiskPathForMode returns the guest disk path inside the libguestfs pod.
func DiskPathForMode(mode corev1.PersistentVolumeMode) string {
	if mode == corev1.PersistentVolumeBlock {
		return BlockDiskPath
	}
	return FSDiskPath
}

// BuildGuestfsJob creates a non-interactive Kubernetes Job mounting the VM's PVC.
func BuildGuestfsJob(spec JobSpec) *batchv1.Job {
	image := spec.Image
	if image == "" {
		image = DefaultGuestfsImage
	}
	var backoff int32 = spec.BackoffLimit
	var ttl int32 = spec.TTLAfterSeconds
	if ttl == 0 {
		ttl = 600
	}

	container := corev1.Container{
		Name:    "guestfs",
		Image:   image,
		Command: []string{"/bin/bash", "-c"},
		Args:    []string{spec.Script},
		Env: []corev1.EnvVar{
			{Name: "LIBGUESTFS_BACKEND", Value: "direct"},
		},
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{},
		},
	}

	if spec.Privileged {
		priv := true
		container.SecurityContext = &corev1.SecurityContext{
			Privileged: &priv,
		}
	}

	if spec.UseKVM {
		kvmQty := resource.MustParse("1")
		container.Resources.Limits[corev1.ResourceName("devices.kubevirt.io/kvm")] = kvmQty
		container.Resources.Requests = corev1.ResourceList{
			corev1.ResourceName("devices.kubevirt.io/kvm"): kvmQty,
		}
	}

	volumes := []corev1.Volume{
		{
			Name: "vm-disk",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: spec.PVCName,
				},
			},
		},
	}

	if spec.VolumeMode == corev1.PersistentVolumeBlock {
		container.VolumeDevices = append(container.VolumeDevices, corev1.VolumeDevice{
			Name:       "vm-disk",
			DevicePath: BlockDiskPath,
		})
	} else {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      "vm-disk",
			MountPath: FSDiskMountDir,
		})
	}

	if spec.SecretName != "" {
		volumes = append(volumes, corev1.Volume{
			Name: "rootpw",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: spec.SecretName,
					Items: []corev1.KeyToPath{
						{Key: "rootpw", Path: "rootpw"},
					},
				},
			},
		})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      "rootpw",
			MountPath: "/secret",
			ReadOnly:  true,
		})
	}

	if spec.RPMPVCName != "" {
		volumes = append(volumes, corev1.Volume{
			Name: "qga-rpms",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: spec.RPMPVCName,
					ReadOnly:  true,
				},
			},
		})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      "qga-rpms",
			MountPath: "/qga-rpms",
			ReadOnly:  true,
		})
	}

	labels := map[string]string{
		"app.kubernetes.io/managed-by": "oc-vmfix",
	}
	if spec.VMNameLabel != "" {
		labels[LabelVMName] = spec.VMNameLabel
	}
	annotations := map[string]string{}
	if spec.PlanHashLabel != "" {
		annotations[AnnotationPlanHash] = spec.PlanHashLabel
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        spec.Name,
			Namespace:   spec.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoff,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app.kubernetes.io/managed-by": "oc-vmfix",
						"vmfix.vmops.io/job":           spec.Name,
					},
				},
				Spec: corev1.PodSpec{
					ServiceAccountName: spec.ServiceAccountName,
					RestartPolicy:      corev1.RestartPolicyNever,
					Containers:         []corev1.Container{container},
					Volumes:            volumes,
				},
			},
		},
	}
}

// BuildPasswordSecret builds a temporary Secret containing the root password.
func BuildPasswordSecret(name, namespace, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "oc-vmfix",
			},
		},
		Type: corev1.SecretTypeOpaque,
		StringData: map[string]string{
			"rootpw": password,
		},
	}
}

// SanitizeName builds a valid Kubernetes resource name suffix from prefix + vmName.
func SanitizeName(prefix, vmName, suffix string) string {
	maxLen := 63
	base := fmt.Sprintf("%s-%s-%s", prefix, vmName, suffix)
	if len(base) <= maxLen {
		return base
	}
	avail := maxLen - len(prefix) - len(suffix) - 2
	if avail < 1 {
		return base[:maxLen]
	}
	return fmt.Sprintf("%s-%s-%s", prefix, vmName[:avail], suffix)
}
