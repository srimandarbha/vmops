package plan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanValidate(t *testing.T) {
	p := NewDefaultPlan("ns1", "vm-1")
	p.Fixes.RootPassword.Enabled = true
	p.Fixes.Network.Enabled = true
	p.Fixes.Network.InterfaceName = "ens192"
	p.Fixes.Network.MACAddress = "52:54:00:aa:bb:cc"
	p.Fixes.Kernel.Enabled = true
	p.Fixes.Kernel.TargetKernel = "5.14.0-362.8.1.el9_3.x86_64"
	p.Fixes.GuestAgent.Enabled = true
	p.Fixes.GuestAgent.Mode = QGAModeFirstBoot

	if err := p.Validate(); err != nil {
		t.Fatalf("expected valid plan, got error: %v", err)
	}
}

func TestPlanValidateRejectsCriticalFstabComment(t *testing.T) {
	p := NewDefaultPlan("ns1", "vm-1")
	p.Fixes.Fstab = FstabFix{
		Action: FstabActionCustom,
		Edits: []FstabEdit{
			{Match: "/boot", Operation: FstabOpComment},
		},
	}
	if err := p.Validate(); err == nil {
		t.Fatalf("expected error when commenting out /boot without ForceCriticalFstab")
	}

	p.Options.ForceCriticalFstab = true
	if err := p.Validate(); err != nil {
		t.Fatalf("expected valid when ForceCriticalFstab=true, got: %v", err)
	}
}

func TestPlanValidateOfflineRPMRequiresPVC(t *testing.T) {
	p := NewDefaultPlan("ns1", "vm-1")
	p.Fixes.GuestAgent = GuestAgentFix{
		Enabled: true,
		Mode:    QGAModeOfflineRPM,
	}
	if err := p.Validate(); err == nil {
		t.Fatalf("expected error when rpmPVC is empty in offline-rpm mode")
	}
	p.Fixes.GuestAgent.RPMPVC = "qga-rpms"
	if err := p.Validate(); err != nil {
		t.Fatalf("expected valid plan, got: %v", err)
	}
}

func TestParseBulkCSV(t *testing.T) {
	csvData := `namespace,vm_name,interface_name,mac_override,reset_root_pw,expire_root_pw,install_qga,qga_mode,qga_rpm_pvc,kernel,rebuild_initramfs,fstab_action,snapshot,selinux_relabel
app-prod,web-01,ens192,,true,true,true,firstboot,,,false,nofail-nonroot,true,true
,web-02,ens224,52:54:00:11:22:33,false,false,true,offline-rpm,rpm-pvc,5.14.0-362.el9.x86_64,true,none,false,true
`
	plans, err := ParseBulkCSV(strings.NewReader(csvData), "default-ns")
	if err != nil {
		t.Fatalf("ParseBulkCSV failed: %v", err)
	}
	if len(plans) != 2 {
		t.Fatalf("expected 2 plans, got %d", len(plans))
	}
	if plans[0].Metadata.Namespace != "app-prod" || !plans[0].Fixes.RootPassword.Enabled || !plans[0].Options.WaitForAgent {
		t.Fatalf("unexpected first plan: %+v", plans[0])
	}
	if plans[1].Metadata.Namespace != "default-ns" || plans[1].Fixes.GuestAgent.Mode != QGAModeOfflineRPM || !plans[1].Fixes.Kernel.Enabled {
		t.Fatalf("unexpected second plan: %+v", plans[1])
	}
}

func TestParseBulkCSVRejectsDuplicates(t *testing.T) {
	csvData := `namespace,vm_name,reset_root_pw
app-prod,web-01,true
app-prod,web-01,false
`
	if _, err := ParseBulkCSV(strings.NewReader(csvData), ""); err == nil {
		t.Fatalf("expected duplicate VM error")
	}
}

func TestWriteBulkReportAndRoundTripYAML(t *testing.T) {
	tmp := t.TempDir()
	reportPath := filepath.Join(tmp, "report.csv")
	err := WriteBulkReport(reportPath, []BulkReportRow{
		{
			Namespace:      "app-prod",
			VMName:         "web-01",
			PVC:            "web-01-root",
			VolumeMode:     "Block",
			Status:         "success",
			ChangesApplied: "root-pw;net(ens192);qga(firstboot)",
			Snapshot:       "vmfix-snap-web-01-123",
			AgentConnected: "true",
			DurationSec:    42.5,
		},
	})
	if err != nil {
		t.Fatalf("WriteBulkReport failed: %v", err)
	}
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if !strings.Contains(string(data), "web-01,web-01-root,Block,success") {
		t.Fatalf("unexpected report content:\n%s", string(data))
	}

	planPath := filepath.Join(tmp, "plan.yaml")
	orig := NewDefaultPlan("app-prod", "web-01")
	orig.Fixes.Network.Enabled = true
	orig.Fixes.Network.InterfaceName = "ens192"
	if err := SavePlan(planPath, orig); err != nil {
		t.Fatalf("SavePlan failed: %v", err)
	}
	loaded, err := LoadPlan(planPath)
	if err != nil {
		t.Fatalf("LoadPlan failed: %v", err)
	}
	if loaded.Metadata.VMName != "web-01" || loaded.Fixes.Network.InterfaceName != "ens192" {
		t.Fatalf("round-trip mismatch: %+v", loaded)
	}
}

func TestPlanHashDeterministicAndSensitive(t *testing.T) {
	a := NewDefaultPlan("app-prod", "web-01")
	a.Fixes.RootPassword = RootPasswordFix{Enabled: true, Version: "v1"}
	a.Options.JobTimeoutSeconds = 900

	b := NewDefaultPlan("app-prod", "web-01")
	b.Fixes.RootPassword = RootPasswordFix{Enabled: true, Version: "v1"}
	b.Options.JobTimeoutSeconds = 1800 // runtime-only field should NOT change hash

	if a.PlanHash() != b.PlanHash() {
		t.Fatalf("expected identical hashes across runtime-only option changes: %s vs %s", a.PlanHash(), b.PlanHash())
	}

	b.Fixes.RootPassword.Version = "v2"
	if a.PlanHash() == b.PlanHash() {
		t.Fatalf("expected different hash when pw_version changes")
	}
}

func TestLoadFailedKeysFromReport(t *testing.T) {
	tmp := t.TempDir()
	rp := filepath.Join(tmp, "results.csv")
	err := WriteBulkReport(rp, []BulkReportRow{
		{Namespace: "ns1", VMName: "vm-ok", Status: "success"},
		{Namespace: "ns1", VMName: "vm-unchanged", Status: "unchanged"},
		{Namespace: "ns1", VMName: "vm-fail", Status: "failed"},
		{Namespace: "ns2", VMName: "vm-partial", Status: "partial"},
		{Namespace: "ns2", VMName: "vm-cancel", Status: "cancelled"},
	})
	if err != nil {
		t.Fatalf("WriteBulkReport failed: %v", err)
	}
	keys, err := LoadFailedKeysFromReport(rp)
	if err != nil {
		t.Fatalf("LoadFailedKeysFromReport failed: %v", err)
	}
	if len(keys) != 3 || !keys["ns1/vm-fail"] || !keys["ns2/vm-partial"] || !keys["ns2/vm-cancel"] {
		t.Fatalf("unexpected retry keys: %+v", keys)
	}
}

func TestParseBulkCSVPWVersion(t *testing.T) {
	csvData := `namespace,vm_name,reset_root_pw,pw_version
app-prod,web-01,true,2026-q4
`
	plans, err := ParseBulkCSV(strings.NewReader(csvData), "")
	if err != nil {
		t.Fatalf("ParseBulkCSV failed: %v", err)
	}
	if plans[0].Fixes.RootPassword.Version != "2026-q4" {
		t.Fatalf("expected pw_version 2026-q4, got %q", plans[0].Fixes.RootPassword.Version)
	}
}
