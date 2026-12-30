package runner

import (
	"bytes"
	"context"
	"testing"

	"github.com/sdarbha/vmops/internal/kube"
	"github.com/sdarbha/vmops/internal/plan"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func newFakeClient(vm *unstructured.Unstructured, vmi *unstructured.Unstructured, pvc *corev1.PersistentVolumeClaim) *kube.Client {
	scheme := runtime.NewScheme()
	var objs []runtime.Object
	if vm != nil {
		objs = append(objs, vm)
	}
	if vmi != nil {
		objs = append(objs, vmi)
	}
	listKinds := map[schema.GroupVersionResource]string{
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}:                "VirtualMachineList",
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}:        "VirtualMachineInstanceList",
		{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}:    "VolumeSnapshotList",
	}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, objs...)
	core := kubefake.NewSimpleClientset(pvc)
	return &kube.Client{
		Core:             core,
		Dynamic:          dyn,
		DefaultNamespace: "app-prod",
	}
}

func sampleVMAndPVC(annotations map[string]string) (*unstructured.Unstructured, *corev1.PersistentVolumeClaim) {
	blockMode := corev1.PersistentVolumeBlock
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "web-01-root", Namespace: "app-prod"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeMode: &blockMode},
	}
	vm := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "kubevirt.io/v1",
			"kind":       "VirtualMachine",
			"metadata": map[string]any{
				"name":        "web-01",
				"namespace":   "app-prod",
				"annotations": toStringMapAny(annotations),
			},
			"spec": map[string]any{
				"runStrategy": "Always",
				"template": map[string]any{
					"spec": map[string]any{
						"domain": map[string]any{
							"devices": map[string]any{
								"disks": []any{
									map[string]any{"name": "rootdisk"},
								},
								"interfaces": []any{
									map[string]any{"name": "default", "macAddress": "52:54:00:aa:bb:cc"},
								},
							},
						},
						"volumes": []any{
							map[string]any{
								"name": "rootdisk",
								"persistentVolumeClaim": map[string]any{
									"claimName": "web-01-root",
								},
							},
						},
					},
				},
			},
		},
	}
	return vm, pvc
}

func toStringMapAny(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func TestApplyPlanSkipsUnchangedVM(t *testing.T) {
	p := plan.NewDefaultPlan("app-prod", "web-01")
	p.Fixes.Network = plan.NetworkFix{Enabled: true, InterfaceName: "ens192", ActivateOnBoot: true}

	vm, pvc := sampleVMAndPVC(map[string]string{
		kube.AnnotationPlanHash: p.PlanHash(),
		kube.AnnotationStatus:   "succeeded",
	})
	client := newFakeClient(vm, nil, pvc)

	var logs bytes.Buffer
	r := &Runner{Client: client, Opts: Options{LogOut: &logs}}
	row := r.ApplyPlan(context.Background(), p)
	if row.Status != "unchanged" {
		t.Fatalf("expected status unchanged, got %q (err=%s)", row.Status, row.Error)
	}
	if row.PlanHash != p.PlanHash() {
		t.Fatalf("expected plan hash %s in report row, got %s", p.PlanHash(), row.PlanHash)
	}
}

func TestApplyPlanSkipsAlreadyConnectedQGA(t *testing.T) {
	p := plan.NewDefaultPlan("app-prod", "web-01")
	p.Fixes.GuestAgent = plan.GuestAgentFix{Enabled: true, Mode: plan.QGAModeFirstBoot}

	vm, pvc := sampleVMAndPVC(nil)
	vmi := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "kubevirt.io/v1",
			"kind":       "VirtualMachineInstance",
			"metadata":   map[string]any{"name": "web-01", "namespace": "app-prod"},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{"type": "AgentConnected", "status": "True"},
				},
			},
		},
	}
	client := newFakeClient(vm, vmi, pvc)

	var logs bytes.Buffer
	r := &Runner{Client: client, Opts: Options{LogOut: &logs}}
	row := r.ApplyPlan(context.Background(), p)
	if row.Status != "unchanged" {
		t.Fatalf("expected unchanged when QGA already connected, got %q (err=%s)", row.Status, row.Error)
	}
	if row.AgentConnected != "true" {
		t.Fatalf("expected agent_connected=true, got %q", row.AgentConnected)
	}
}

func TestValidationFailureDoesNotClobberSucceededAnnotation(t *testing.T) {
	p := plan.NewDefaultPlan("app-prod", "web-01")
	p.Fixes.Network = plan.NetworkFix{Enabled: true, InterfaceName: "bad iface!"} // invalid

	vm, pvc := sampleVMAndPVC(map[string]string{
		kube.AnnotationPlanHash: "sha256:existing",
		kube.AnnotationStatus:   "succeeded",
	})
	client := newFakeClient(vm, nil, pvc)

	var logs bytes.Buffer
	r := &Runner{Client: client, Opts: Options{LogOut: &logs}}
	row := r.ApplyPlan(context.Background(), p)
	if row.Status != "failed" {
		t.Fatalf("expected failed status for invalid plan, got %q", row.Status)
	}

	info, err := client.GetVMInfo(context.Background(), "app-prod", "web-01")
	if err != nil {
		t.Fatalf("GetVMInfo failed: %v", err)
	}
	if info.Annotations[kube.AnnotationStatus] != "succeeded" {
		t.Fatalf("expected prior succeeded annotation to remain intact, got %q", info.Annotations[kube.AnnotationStatus])
	}
}

func TestApplyPlanRefusesToClobberActiveJob(t *testing.T) {
	p := plan.NewDefaultPlan("app-prod", "web-01")
	p.Fixes.Network = plan.NetworkFix{Enabled: true, InterfaceName: "ens192", ActivateOnBoot: true}

	vm, pvc := sampleVMAndPVC(nil)
	client := newFakeClient(vm, nil, pvc)
	_, err := client.Core.BatchV1().Jobs("app-prod").Create(context.Background(), &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vmfix-web-01-running",
			Namespace: "app-prod",
			Labels:    map[string]string{kube.LabelVMName: "web-01"},
		},
		Status: batchv1.JobStatus{Active: 1},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("seed active job: %v", err)
	}

	var logs bytes.Buffer
	r := &Runner{Client: client, Opts: Options{LogOut: &logs}}
	row := r.ApplyPlan(context.Background(), p)
	if row.Status != "failed" || !bytes.Contains([]byte(row.Error), []byte("currently active")) {
		t.Fatalf("expected refusal due to active job, got status=%q err=%q", row.Status, row.Error)
	}
}
