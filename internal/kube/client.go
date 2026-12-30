package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

var (
	vmGVR = schema.GroupVersionResource{
		Group:    "kubevirt.io",
		Version:  "v1",
		Resource: "virtualmachines",
	}
	vmiGVR = schema.GroupVersionResource{
		Group:    "kubevirt.io",
		Version:  "v1",
		Resource: "virtualmachineinstances",
	}
	volumeSnapshotGVR = schema.GroupVersionResource{
		Group:    "snapshot.storage.k8s.io",
		Version:  "v1",
		Resource: "volumesnapshots",
	}
)

const (
	AnnotationPlanHash    = "vmfix.vmops.io/plan-hash"
	AnnotationStatus      = "vmfix.vmops.io/status"
	AnnotationLastApplied = "vmfix.vmops.io/last-applied"
	LabelVMName           = "vmfix.vmops.io/vm"
	LabelPlanHash         = "vmfix.vmops.io/plan-hash"
)

// VMInfo captures the metadata extracted from a KubeVirt VirtualMachine and its boot PVC.
type VMInfo struct {
	Namespace   string
	Name        string
	BootPVC     string
	VolumeMode  corev1.PersistentVolumeMode
	PrimaryMAC  string
	RunStrategy string
	HasRunning  bool
	Running     bool
	Annotations map[string]string
}

// Client wraps typed and dynamic Kubernetes clients for OpenShift Virtualization operations.
type Client struct {
	Core             kubernetes.Interface
	Dynamic          dynamic.Interface
	DefaultNamespace string
}

// NewClient loads kubeconfig (standard rules / KUBECONFIG / in-cluster).
func NewClient(kubeconfig string, namespaceOverride string) (*Client, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if namespaceOverride != "" {
		overrides.Context.Namespace = namespaceOverride
	}
	cfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)
	restCfg, err := cfg.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	ns, _, err := cfg.Namespace()
	if err != nil || ns == "" {
		ns = "default"
	}
	core, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create dynamic client: %w", err)
	}
	return &Client{
		Core:             core,
		Dynamic:          dyn,
		DefaultNamespace: ns,
	}, nil
}

// GetVMInfo fetches a KubeVirt VM, resolves its boot PVC & volumeMode, and reads its primary MAC.
func (c *Client) GetVMInfo(ctx context.Context, namespace, name string) (*VMInfo, error) {
	vm, err := c.Dynamic.Resource(vmGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get VirtualMachine %s/%s: %w", namespace, name, err)
	}

	info := &VMInfo{
		Namespace:   namespace,
		Name:        name,
		Annotations: vm.GetAnnotations(),
	}
	if info.Annotations == nil {
		info.Annotations = map[string]string{}
	}

	if rs, ok, _ := unstructured.NestedString(vm.Object, "spec", "runStrategy"); ok {
		info.RunStrategy = rs
	}
	if running, ok, _ := unstructured.NestedBool(vm.Object, "spec", "running"); ok {
		info.HasRunning = true
		info.Running = running
	}

	// Resolve primary MAC strictly from interfaces[0] so multi-NIC VMs never silently pick a secondary NIC.
	if ifaces, ok, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "devices", "interfaces"); ok && len(ifaces) > 0 {
		if m, ok := ifaces[0].(map[string]any); ok {
			if mac, found := m["macAddress"].(string); found && mac != "" {
				info.PrimaryMAC = mac
			}
		}
	}

	// Resolve boot volume name (first disk with lowest bootOrder or first disk).
	bootVolName := resolveBootVolumeName(vm.Object)
	if bootVolName == "" {
		return nil, fmt.Errorf("could not determine boot disk volume for VM %s/%s", namespace, name)
	}

	vols, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")
	for _, raw := range vols {
		v, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if v["name"] != bootVolName {
			continue
		}
		if pvc, ok := v["persistentVolumeClaim"].(map[string]any); ok {
			if cn, ok := pvc["claimName"].(string); ok {
				info.BootPVC = cn
			}
		} else if dv, ok := v["dataVolume"].(map[string]any); ok {
			if dvn, ok := dv["name"].(string); ok {
				info.BootPVC = dvn
			}
		}
		break
	}
	if info.BootPVC == "" {
		return nil, fmt.Errorf("boot volume %q of VM %s/%s is not backed by a PVC or DataVolume", bootVolName, namespace, name)
	}

	pvc, err := c.Core.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, info.BootPVC, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get boot PVC %s/%s: %w", namespace, info.BootPVC, err)
	}
	if pvc.Spec.VolumeMode != nil {
		info.VolumeMode = *pvc.Spec.VolumeMode
	} else {
		info.VolumeMode = corev1.PersistentVolumeFilesystem
	}

	return info, nil
}

func resolveBootVolumeName(obj map[string]any) string {
	disks, _, _ := unstructured.NestedSlice(obj, "spec", "template", "spec", "domain", "devices", "disks")
	var bestName string
	var bestOrder int64 = 1<<62 - 1
	for _, raw := range disks {
		d, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, isCD := d["cdrom"]; isCD {
			continue
		}
		name, _ := d["name"].(string)
		if name == "" {
			continue
		}
		if order, ok := d["bootOrder"].(int64); ok && order < bestOrder {
			bestOrder = order
			bestName = name
		} else if bestName == "" {
			bestName = name
		}
	}
	return bestName
}

// IsVMIRunning checks if a VirtualMachineInstance currently exists.
func (c *Client) IsVMIRunning(ctx context.Context, namespace, name string) (bool, error) {
	_, err := c.Dynamic.Resource(vmiGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// StopVM halts the VM and waits until its VirtualMachineInstance is gone.
func (c *Client) StopVM(ctx context.Context, info *VMInfo, timeout time.Duration) error {
	var patch []byte
	if info.HasRunning && info.RunStrategy == "" {
		patch = []byte(`{"spec":{"running":false}}`)
	} else {
		patch = []byte(`{"spec":{"runStrategy":"Halted"}}`)
	}
	if _, err := c.Dynamic.Resource(vmGVR).Namespace(info.Namespace).Patch(
		ctx, info.Name, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return fmt.Errorf("halt VM %s/%s: %w", info.Namespace, info.Name, err)
	}

	deadline := time.Now().Add(timeout)
	for {
		running, err := c.IsVMIRunning(ctx, info.Namespace, info.Name)
		if err != nil {
			return err
		}
		if !running {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for VMI %s/%s to terminate", info.Namespace, info.Name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// StartVM restores the VM's previous runStrategy/running state.
func (c *Client) StartVM(ctx context.Context, info *VMInfo) error {
	var patch []byte
	if info.HasRunning && info.RunStrategy == "" {
		patch = []byte(`{"spec":{"running":true}}`)
	} else {
		rs := info.RunStrategy
		if rs == "" || rs == "Halted" {
			rs = "Always"
		}
		patch = []byte(fmt.Sprintf(`{"spec":{"runStrategy":%q}}`, rs))
	}
	if _, err := c.Dynamic.Resource(vmGVR).Namespace(info.Namespace).Patch(
		ctx, info.Name, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return fmt.Errorf("start VM %s/%s: %w", info.Namespace, info.Name, err)
	}
	return nil
}

// SetVMAnnotations patches vmfix idempotency annotations onto the VirtualMachine.
func (c *Client) SetVMAnnotations(ctx context.Context, namespace, name string, annotations map[string]string) error {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": annotations,
		},
	})
	if err != nil {
		return fmt.Errorf("marshal annotations patch: %w", err)
	}
	if _, err := c.Dynamic.Resource(vmGVR).Namespace(namespace).Patch(
		ctx, name, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return fmt.Errorf("patch annotations on VirtualMachine %s/%s: %w", namespace, name, err)
	}
	return nil
}

// IsAgentConnected returns true if the running VMI reports AgentConnected=True.
func (c *Client) IsAgentConnected(ctx context.Context, namespace, name string) (bool, error) {
	vmi, err := c.Dynamic.Resource(vmiGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	conds, _, _ := unstructured.NestedSlice(vmi.Object, "status", "conditions")
	for _, raw := range conds {
		cm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if cm["type"] == "AgentConnected" && cm["status"] == "True" {
			return true, nil
		}
	}
	return false, nil
}

// WaitForGuestAgent polls VMI status until AgentConnected=True.
func (c *Client) WaitForGuestAgent(ctx context.Context, namespace, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		connected, err := c.IsAgentConnected(ctx, namespace, name)
		if err != nil {
			return err
		}
		if connected {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for AgentConnected on %s/%s", namespace, name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// FindVolumeSnapshotByPlanHash returns the name of an existing ready VolumeSnapshot for a PVC and plan hash, if any.
func (c *Client) FindVolumeSnapshotByPlanHash(ctx context.Context, namespace, pvcName, planHash string) (string, error) {
	list, err := c.Dynamic.Resource(volumeSnapshotGVR).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", LabelPlanHash, shortHashLabel(planHash)),
	})
	if err != nil {
		return "", err
	}
	for _, item := range list.Items {
		src, _, _ := unstructured.NestedString(item.Object, "spec", "source", "persistentVolumeClaimName")
		if src == pvcName {
			return item.GetName(), nil
		}
	}
	return "", nil
}

// shortHashLabel converts "sha256:abcdef..." into a valid K8s label value.
func shortHashLabel(hash string) string {
	return strings.TrimPrefix(hash, "sha256:")
}

// CreateVolumeSnapshot takes a snapshot of the PVC before disk mutation and waits until readyToUse.
func (c *Client) CreateVolumeSnapshot(ctx context.Context, namespace, pvcName, snapName, planHash string, timeout time.Duration) error {
	labels := map[string]any{
		"app.kubernetes.io/managed-by": "oc-vmfix",
	}
	if planHash != "" {
		labels[LabelPlanHash] = shortHashLabel(planHash)
	}
	snap := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "snapshot.storage.k8s.io/v1",
			"kind":       "VolumeSnapshot",
			"metadata": map[string]any{
				"name":      snapName,
				"namespace": namespace,
				"labels":    labels,
			},
			"spec": map[string]any{
				"source": map[string]any{
					"persistentVolumeClaimName": pvcName,
				},
			},
		},
	}
	if _, err := c.Dynamic.Resource(volumeSnapshotGVR).Namespace(namespace).Create(ctx, snap, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create VolumeSnapshot %s/%s: %w", namespace, snapName, err)
	}

	deadline := time.Now().Add(timeout)
	for {
		cur, err := c.Dynamic.Resource(volumeSnapshotGVR).Namespace(namespace).Get(ctx, snapName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if ready, ok, _ := unstructured.NestedBool(cur.Object, "status", "readyToUse"); ok && ready {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for VolumeSnapshot %s/%s to become ready", namespace, snapName)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// RunJobAndCollectLogs creates a Job, waits for completion, returns its pod logs, and reports success/error.
// If streamOut is non-nil, pod logs are streamed live to streamOut while the Job runs.
func (c *Client) RunJobAndCollectLogs(ctx context.Context, job *batchv1.Job, timeout time.Duration, streamOut io.Writer) (string, error) {
	created, err := c.Core.BatchV1().Jobs(job.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("create Job %s/%s: %w", job.Namespace, job.Name, err)
	}

	var logBuf bytes.Buffer
	streamDone := make(chan struct{})
	streamStarted := false
	startStream := func() {
		if streamOut == nil || streamStarted {
			return
		}
		streamStarted = true
		go func() {
			defer close(streamDone)
			_ = c.streamJobPodLogs(ctx, created.Namespace, created.Name, io.MultiWriter(&logBuf, streamOut))
		}()
	}

	deadline := time.Now().Add(timeout)
	var jobErr error
	for {
		if streamOut != nil && !streamStarted {
			if ready, _ := c.isJobPodLoggable(ctx, created.Namespace, created.Name); ready {
				startStream()
			}
		}

		cur, err := c.Core.BatchV1().Jobs(created.Namespace).Get(ctx, created.Name, metav1.GetOptions{})
		if err != nil {
			return "", err
		}
		if cur.Status.Succeeded > 0 {
			break
		}
		if cur.Status.Failed > 0 {
			jobErr = fmt.Errorf("job %s/%s failed", cur.Namespace, cur.Name)
			break
		}
		if time.Now().After(deadline) {
			jobErr = fmt.Errorf("timed out waiting for job %s/%s", cur.Namespace, cur.Name)
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	if streamStarted {
		select {
		case <-streamDone:
		case <-time.After(5 * time.Second):
		}
	}

	logs := logBuf.String()
	var logErr error
	if logs == "" {
		logs, logErr = c.getJobPodLogs(ctx, created.Namespace, created.Name)
		if streamOut != nil && logErr == nil && logs != "" {
			_, _ = io.WriteString(streamOut, logs)
		}
	}

	if jobErr != nil {
		if logErr == nil && logs != "" && streamOut == nil {
			return logs, fmt.Errorf("%w\n--- job logs ---\n%s", jobErr, logs)
		}
		return logs, jobErr
	}
	if logErr != nil {
		return "", fmt.Errorf("job succeeded but failed to read logs: %w", logErr)
	}
	return logs, nil
}

func (c *Client) isJobPodLoggable(ctx context.Context, namespace, jobName string) (bool, error) {
	pods, err := c.Core.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("vmfix.vmops.io/job=%s", jobName),
	})
	if err != nil || len(pods.Items) == 0 {
		return false, err
	}
	phase := pods.Items[0].Status.Phase
	return phase == corev1.PodRunning || phase == corev1.PodSucceeded || phase == corev1.PodFailed, nil
}

func (c *Client) streamJobPodLogs(ctx context.Context, namespace, jobName string, dst io.Writer) error {
	pods, err := c.Core.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("vmfix.vmops.io/job=%s", jobName),
	})
	if err != nil || len(pods.Items) == 0 {
		return err
	}
	req := c.Core.CoreV1().Pods(namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{Follow: true})
	stream, err := req.Stream(ctx)
	if err != nil {
		return err
	}
	defer stream.Close()
	_, err = io.Copy(dst, stream)
	return err
}

// DeleteJobsByVM removes completed/failed leftover oc-vmfix Jobs labeled for a specific VM before a retry.
// It refuses to delete an active Job so concurrent runs cannot clobber each other.
func (c *Client) DeleteJobsByVM(ctx context.Context, namespace, vmName string) error {
	jobs, err := c.Core.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", LabelVMName, vmName),
	})
	if err != nil {
		return err
	}
	policy := metav1.DeletePropagationBackground
	for _, j := range jobs.Items {
		if j.Status.Active > 0 {
			return fmt.Errorf("another oc-vmfix job %s/%s is currently active for VM %s", namespace, j.Name, vmName)
		}
		_ = c.Core.BatchV1().Jobs(namespace).Delete(ctx, j.Name, metav1.DeleteOptions{
			PropagationPolicy: &policy,
		})
	}
	return nil
}

func (c *Client) getJobPodLogs(ctx context.Context, namespace, jobName string) (string, error) {
	pods, err := c.Core.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("vmfix.vmops.io/job=%s", jobName),
	})
	if err != nil {
		return "", err
	}
	if len(pods.Items) == 0 {
		return "", fmt.Errorf("no pod found for job %s/%s", namespace, jobName)
	}
	req := c.Core.CoreV1().Pods(namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{})
	stream, err := req.Stream(ctx)
	if err != nil {
		return "", err
	}
	defer stream.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, stream); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// DeleteJob removes a Job and its pods in the background.
func (c *Client) DeleteJob(ctx context.Context, namespace, name string) error {
	policy := metav1.DeletePropagationBackground
	err := c.Core.BatchV1().Jobs(namespace).Delete(ctx, name, metav1.DeleteOptions{
		PropagationPolicy: &policy,
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// CreateSecret creates a Kubernetes Secret.
func (c *Client) CreateSecret(ctx context.Context, secret *corev1.Secret) error {
	_, err := c.Core.CoreV1().Secrets(secret.Namespace).Create(ctx, secret, metav1.CreateOptions{})
	return err
}

// DeleteSecret deletes a Kubernetes Secret (ignores NotFound).
func (c *Client) DeleteSecret(ctx context.Context, namespace, name string) error {
	err := c.Core.CoreV1().Secrets(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
