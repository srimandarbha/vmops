package fixes

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/sdarbha/vmops/internal/plan"
)

func TestBuildInspectScriptValidBash(t *testing.T) {
	script := BuildInspectScript("/dev/vda")
	if !strings.Contains(script, InspectBeginMarker) || !strings.Contains(script, InspectEndMarker) {
		t.Fatalf("inspect script missing markers")
	}
	if strings.Contains(script, "2>\"$WORKDIR/gf.err\" || true") {
		t.Fatalf("inspect script must not silently swallow guestfish failures")
	}
	if !strings.Contains(script, "Auto-detected Filesystem PVC disk image") {
		t.Fatalf("inspect script should include Filesystem disk image auto-detection")
	}
	assertBashSyntax(t, script)
}

func TestParseInspectLogs(t *testing.T) {
	logs := `some libguestfs startup warning
` + InspectBeginMarker + `
{
  "osRelease": "rhel",
  "osVersionId": "7.9",
  "osMajorVersion": 7,
  "osPrettyName": "Red Hat Enterprise Linux Server 7.9 (Maipo)",
  "selinuxMode": "enforcing",
  "defaultKernel": "/boot/vmlinuz-3.10.0-1160.el7.x86_64",
  "grubConfigPath": "/boot/efi/EFI/redhat/grub.cfg",
  "networkConfigStyle": "ifcfg",
  "hasPersistentNetRules": true,
  "usesBLS": false,
  "qgaInstalled": false,
  "qgaEnabled": false,
  "networkManagerInstalled": true,
  "ifcfgFiles": [
    "/etc/sysconfig/network-scripts/ifcfg-ens192"
  ],
  "nmConnectionFiles": [],
  "fstabLines": [
    "UUID=1234 / xfs defaults 0 0",
    "/dev/sdb1 /data xfs defaults 0 0"
  ],
  "kernels": [
    {"index": 0, "version": "3.10.0-1160.el7.x86_64", "path": "/boot/vmlinuz-3.10.0-1160.el7.x86_64", "default": true},
    {"index": 1, "version": "3.10.0-1127.el7.x86_64", "path": "/boot/vmlinuz-3.10.0-1127.el7.x86_64", "default": false}
  ],
  "linkFiles": [
    {"path": "/etc/systemd/network/10-v2v-ens192.link", "content": "[Match]\nMACAddress=52:54:00:aa:bb:cc\n"}
  ]
}
` + InspectEndMarker + `
trailing noise
`
	res, err := ParseInspectLogs(logs)
	if err != nil {
		t.Fatalf("ParseInspectLogs failed: %v", err)
	}
	if res.OSRelease != "rhel" || res.OSMajorVersion != 7 || res.NetworkConfigStyle != "ifcfg" || !res.HasPersistentNetRules || res.GRUBConfigPath != "/boot/efi/EFI/redhat/grub.cfg" {
		t.Fatalf("unexpected RHEL 7 inspection result: %+v", res)
	}
	if len(res.Kernels) != 2 || len(res.FstabLines) != 2 || res.UsesBLS {
		t.Fatalf("unexpected kernel/fstab result: %+v", res)
	}
}

func TestBuildApplyScriptAllFixesValidBash(t *testing.T) {
	p := plan.NewDefaultPlan("app-prod", "web-01")
	p.Fixes.RootPassword = plan.RootPasswordFix{Enabled: true, ExpireOnFirstLogin: true}
	p.Fixes.Network = plan.NetworkFix{Enabled: true, InterfaceName: "ens192", ActivateOnBoot: true, SyncProfiles: true}
	p.Fixes.Kernel = plan.KernelFix{Enabled: true, TargetKernel: "5.14.0-362.8.1.el9_3.x86_64", RebuildInitramfs: true}
	p.Fixes.Fstab = plan.FstabFix{
		Action: plan.FstabActionCustom,
		Edits: []plan.FstabEdit{
			{Match: "/mnt/stale", Operation: plan.FstabOpComment},
			{LineNumber: 5, Operation: plan.FstabOpNofail},
			{Operation: plan.FstabOpAdd, NewLine: "UUID=abcd /data xfs defaults,nofail 0 0"},
		},
	}
	p.Fixes.GuestAgent = plan.GuestAgentFix{Enabled: true, Mode: plan.QGAModeFirstBoot}

	script, err := BuildApplyScript(p, ApplyContext{
		DiskPath:    "/dev/vda",
		ResolvedMAC: "52:54:00:ab:cd:ef",
	})
	if err != nil {
		t.Fatalf("BuildApplyScript failed: %v", err)
	}

	wants := []string{
		"--root-password",
		"tr -d '\\r\\n'",
		"chmod 600 \"$WORKDIR/rootpw\"",
		"file:\"$WORKDIR/rootpw\"",
		"chage -d 0 root",
		"MACAddress=52:54:00:ab:cd:ef",
		"10-v2v-ens192.link",
		"70-persistent-net.rules",
		"/etc/sysconfig/network-scripts/ifcfg-*",
		"/etc/NetworkManager/system-connections/*.nmconnection",
		"chmod 600",
		"grubby --set-default=",
		"/boot/efi/EFI/redhat/grub.cfg",
		"/boot/grub2/grub.cfg",
		"virtio_blk",
		"test -f /etc/fstab.vmfix.bak || cp -p /etc/fstab /etc/fstab.vmfix.bak",
		"grep -qxF --",
		"After=NetworkManager.service",
		"for attempt in 1 2 3; do",
		"vmfix-firstboot.service",
		"--selinux-relabel",
	}
	for _, w := range wants {
		if !strings.Contains(script, w) {
			t.Fatalf("expected script to contain %q\n--- script ---\n%s", w, script)
		}
	}
	if strings.Contains(script, "After=network-online.target") {
		t.Fatalf("firstboot unit must not wait on network-online.target before running nmcli")
	}
	assertBashSyntax(t, script)
}

func TestBuildApplyScriptOfflineRPM(t *testing.T) {
	p := plan.NewDefaultPlan("airgap", "legacy-01")
	p.Fixes.GuestAgent = plan.GuestAgentFix{
		Enabled: true,
		Mode:    plan.QGAModeOfflineRPM,
		RPMPVC:  "qga-rpms",
	}
	script, err := BuildApplyScript(p, ApplyContext{DiskPath: "/disks/disk.img"})
	if err != nil {
		t.Fatalf("BuildApplyScript failed: %v", err)
	}
	if !strings.Contains(script, "--copy-in") || !strings.Contains(script, "/qga-rpms:/tmp/vmfix-qga-rpms") || !strings.Contains(script, "find '/qga-rpms' -type f -name '*.rpm'") {
		t.Fatalf("expected recursive offline RPM discovery and copy-in, got:\n%s", script)
	}
	assertBashSyntax(t, script)
}

func assertBashSyntax(t *testing.T, script string) {
	t.Helper()
	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n failed: %v\noutput: %s\n--- script ---\n%s", err, string(out), script)
	}
}
