# `oc-vmfix` Comprehensive Documentation & Architecture Guide

> **Start here for the big picture.**  
> - Why & goals: [INTENT.md](../INTENT.md)  
> - Formal contracts & specs: [SPEC.md](../SPEC.md) & [specs/](../specs/)  
> - VS Code + Fable / Gemini Helium setup: [docs/VSCODE_SETUP.md](VSCODE_SETUP.md)

---

## 1. Problem Statement (Why This Plugin Exists)

After migrating Linux VMs from **VMware to OpenShift Virtualization** (via MTV / Forklift), admins routinely spend 10–25 minutes *per VM* doing manual console work:

1. Setting the VM to paused start mode in the OpenShift UI, rebooting, and interrupting GRUB over VNC to append `rd.break selinux=0`.
2. Remounting `/sysroot` read-write, `chroot /sysroot`, resetting the root password, relabeling SELinux, and rebooting.
3. Fixing `/etc/systemd/network/10-v2v-<iface>.link` (`[Match] MACAddress=...`, `[Link] Name=...`), reconciling RHEL 7/8 `ifcfg-*`, RHEL 8/9 `.nmconnection`, or `70-persistent-net.rules`, and running `nmcli conn reload && nmcli conn up "<iface>"`.
4. Commenting out unreachable VMware/NFS `/etc/fstab` entries or adding `nofail`.
5. Rolling back to an older installed kernel (and ensuring `virtio` drivers exist in its `initramfs`).
6. Bringing networking up, rebooting, and installing/enabling `qemu-guest-agent`.

**`oc-vmfix`** replaces all of that with **offline, single-pass, idempotent `libguestfs-tools` (`virt-customize`) Jobs** attached directly to each VM's boot PVC.

---

## 2. Prerequisites

### A. Workstation
| Requirement | Details |
| --- | --- |
| **`oc` CLI** | Authenticated to your OpenShift cluster (`oc login ...` or `KUBECONFIG`) |
| **Go 1.24+** | Required only to build from source (pre-built binary lives at `bin/oc-vmfix`) |
| **ANSI-capable terminal** | For interactive arrow/checkbox TUI (graceful numbered-prompt fallback in non-TTY) |
| **Optional:** `jq` | Handy for inspecting VM annotations and JSON output |

### B. OpenShift Virtualization Cluster
1. **OpenShift Virtualization (CNV / KubeVirt)** installed and healthy.
2. **Finished MTV migration:** Ensure CDI importer/conversion pods have completed and released the VM's boot PVC.
3. **`libguestfs-tools` image reachable:**
   - Default: `registry.redhat.io/container-native-virtualization/libguestfs-tools-rhel9:latest`
   - Disconnected clusters: find your mirrored image with:
     ```bash
     oc get csv -n openshift-cnv -o yaml | grep -i libguestfs | head -n 5
     ```
     and pass `--guestfs-image <mirrored-image>` (or set `guestfsImage` in YAML / `guestfs_image` in CSV).
4. **Boot PVC type:** Supports `persistentVolumeClaim` and `dataVolume` volumes in both **`Block`** (`/dev/vda`) and **`Filesystem`** (`/disks/disk.img`) modes.
5. **KVM acceleration (optional):** Worker nodes with `devices.kubevirt.io/kvm` make `virt-customize` much faster. If unavailable, pass `--no-kvm` (`use_kvm=false` in CSV).
6. **`VolumeSnapshotClass` (optional):** Required only when using `--snapshot-before` / `snapshot=true`.
7. **RBAC:** Apply [deploy/rbac.yaml](../deploy/rbac.yaml) and bind `oc-vmfix-operator` to the operator user/group/ServiceAccount in the target namespace(s).

### C. Guest VM
- **Supported OS:** Linux VMs supported by `libguestfs` (primary target: **RHEL 7, 8, and 9**; best-effort `apt-get` path for QGA).
- **Root password / fstab / `.link`:** Works offline with no network required.
- **Kernel rollback:** Target kernel must already exist under `/boot/vmlinuz-<version>` with `grubby` or `grub2-set-default`.
- **`qemu-guest-agent`:**
  - `firstboot` mode requires reachable repos (Red Hat CDN, Satellite, or internal mirror) after boot.
  - `offline-rpm` mode requires a PVC in the same namespace containing `qemu-guest-agent*.rpm` (and dependencies).
- **`AgentConnected` check:** VM needs the standard KubeVirt guest-agent virtio channel (included by default in OpenShift Virtualization templates).

---

## 3. Implementation Plan & Phase Status

| Phase | Deliverable | Key Files | Status |
| --- | --- | --- | --- |
| 1 | Module init, `RemediationPlan`, CSV loader, validation | `go.mod`, `internal/plan/*` | Complete |
| 2 | Guestfs read-only inspect & single-pass apply builders | `internal/fixes/*` | Complete |
| 3 | KubeVirt client (`VM`, `VMI`, `PVC`, `Snapshot`, `Job`, `Secret`) | `internal/kube/*` | Complete |
| 4 | Orchestrator (`InspectVM`, `ApplyPlan`, `RunBulk`) | `internal/runner/*` | Complete |
| 5 | Raw-mode interactive TUI + `LiveLogWriter` streaming | `internal/tui/tui.go` | Complete |
| 6 | CLI plugin entry point (`oc-vmfix`) | `cmd/oc-vmfix/main.go` | Complete |
| 7 | Idempotency (`PlanHash`, `pw_version`, annotations, snapshot reuse, incremental report, `--retry-failed`) | `plan/`, `kube/`, `runner/`, `fixes/` | Complete |
| 8 | RHEL 7/8/9 awareness (`ifcfg-*`, `.nmconnection`, `70-persistent-net.rules`, BIOS & UEFI `grub.cfg`) | `fixes/`, `plan/`, `tui/`, `main.go` | Complete |
| 9 | Spec-driven docs, RBAC manifest, VS Code setup | `INTENT.md`, `SPEC.md`, `specs/`, `docs/`, `deploy/`, `.vscode/` | Complete |
| 10 | Live cluster validation on non-prod migrated RHEL 7/8/9 VMs | Cluster run | Pending |

---

## 4. How to Use `oc-vmfix`

### Build & Install
```bash
cd /home/sdarbha/Projects/vmops
make test           # go test -v ./... (includes bash -n script validation & fake-cluster runner tests)
make vet            # go vet ./...
make build          # static Linux amd64 binary (CGO_ENABLED=0, stripped; zero glibc dependency for RHEL 7/8/9/10)
make build-windows  # cross-compiles bin/oc-vmfix.exe for Windows 11 (amd64)
make install        # installs bin/oc-vmfix to /usr/local/bin/oc-vmfix
oc plugin list | grep vmfix
oc vmfix version
```

**Windows 11 PowerShell (native build):**
```powershell
$env:CGO_ENABLED="0"
go build -trimpath -ldflags="-s -w" -o bin\oc-vmfix.exe .\cmd\oc-vmfix
```
Add `oc-vmfix.exe` to a directory on `%PATH%` (such as alongside `oc.exe`). Use Windows Terminal for full ANSI TUI colors (`j`/`k` work as fallbacks if arrow keys differ in a console host).

**RHEL 8 runtime packages:** Only `openshift-clients` (`oc`) and `ca-certificates` are required on the jumpbox—no `libguestfs-tools`, `virtctl`, Python, or Go are needed because disk remediation runs inside the OpenShift Job pod.

### Mode 1: Interactive TUI (Single VM, with Live Logs)
```bash
oc vmfix web-01 -n app-prod
# Add --no-kvm if nodes lack KVM, or --guestfs-image <mirror> in disconnected clusters
# Add --save-plan web-01.plan.yaml to export the chosen plan
```

### Mode 2: Non-Interactive Single VM (Flags)
```bash
oc vmfix web-01 -n app-prod \
  --reset-root-password \
  --expire-root-password \
  --interface ens192 \
  --kernel 5.14.0-362.8.1.el9_3.x86_64 \
  --fstab-action nofail-nonroot \
  --install-qga \
  --snapshot-before \
  --wait-for-agent \
  --stream-logs
```

### Mode 3: Inspect & Declarative YAML Plan
```bash
# Read-only inspection
oc vmfix inspect web-01 -n app-prod
oc vmfix inspect web-01 -n app-prod -o json
oc vmfix inspect web-01 -n app-prod -o yaml > web-01.plan.yaml

# Dry-run and apply
oc vmfix apply -f web-01.plan.yaml --dry-run
oc vmfix apply -f web-01.plan.yaml --password-secret vmfix-rootpw --stream-logs
```

### Mode 4: Idempotent Bulk CSV Mode (Migration Waves)
```bash
# Create a shared root password Secret (never put passwords in CSV!)
oc create secret generic vmfix-rootpw -n app-prod --from-literal=rootpw='TempPass123!'

# Generate a template or edit examples/vms.csv
oc vmfix template csv > vms.csv

# 1. Dry-run validate every row
oc vmfix bulk -f vms.csv --dry-run --password-secret vmfix-rootpw

# 2. Execute in batches of 4 with incremental CSV report
oc vmfix bulk -f vms.csv --concurrency 4 --password-secret vmfix-rootpw --report run1.csv

# 3. Re-run safely -> already-succeeded VMs are skipped as `unchanged`
oc vmfix bulk -f vms.csv --concurrency 4 --password-secret vmfix-rootpw --report run2.csv

# 4. Retry only failed/partial/cancelled rows
oc vmfix bulk -f vms.csv --retry-failed run1.csv --password-secret vmfix-rootpw --report retry.csv

# 5. Force re-application (or bump pw_version in CSV to rotate passwords)
oc vmfix bulk -f vms.csv --force --password-secret vmfix-rootpw --report forced.csv
```

---

## 5. Complete Pseudocode Reference

### 5.1 Boot PVC & VM Resolution (`internal/kube/client.go`)
```text
FUNCTION GetVMInfo(namespace, vmName):
    vm = Dynamic.Get("kubevirt.io/v1/virtualmachines", namespace, vmName)
    info.annotations = vm.metadata.annotations
    info.runStrategy = vm.spec.runStrategy
    info.running     = vm.spec.running
    info.primaryMAC  = first non-empty macAddress in vm.spec.template.spec.domain.devices.interfaces

    disks = vm.spec.template.spec.domain.devices.disks
    bootVol = disk with lowest bootOrder (excluding cdrom), else first non-cdrom disk
    volume = match bootVol in vm.spec.template.spec.volumes
    info.bootPVC = volume.persistentVolumeClaim.claimName OR volume.dataVolume.name

    pvc = Core.GetPVC(namespace, info.bootPVC)
    info.volumeMode = pvc.spec.volumeMode ?? Filesystem
    RETURN info
```

### 5.2 Read-Only Guest Inspection (`internal/fixes/inspect.go`)
```text
FUNCTION InspectVM(namespace, vmName):
    info = GetVMInfo(namespace, vmName)
    IF IsVMIRunning(info): StopVM(info)
    job = BuildGuestfsJob(info.bootPVC, info.volumeMode, BuildInspectScript(diskPath))
    logs = RunJobAndCollectLogs(job, streamOut = LiveLogWriter if enabled)
    RETURN info, ParseInspectLogs(logs) // JSON between __VMFIX_INSPECT_BEGIN__ and __VMFIX_INSPECT_END__

SCRIPT BuildInspectScript(disk):
    run `guestfish --ro -a "$disk" -i`:
      - cat /etc/os-release, /etc/selinux/config, /etc/fstab
      - list /etc/systemd/network/*.link
      - list /etc/sysconfig/network-scripts/ifcfg-* (exclude ifcfg-lo)
      - list /etc/NetworkManager/system-connections/*.nmconnection
      - check /etc/udev/rules.d/70-persistent-net.rules
      - detect grub.cfg: /boot/efi/EFI/redhat/grub.cfg -> /boot/efi/EFI/*/grub.cfg -> /boot/grub2/grub.cfg
      - check BLS: /boot/loader/entries/*.conf
      - run grubby --default-kernel & grubby --info=ALL (fallback: /boot/vmlinuz-* excluding rescue)
      - check qemu-guest-agent installed & enabled symlinks
      - check command -v nmcli
    extract exact contents of each *.link via virt-cat --ro
    derive networkConfigStyle: ifcfg | nmconnection | mixed | unknown
    emit JSON between BEGIN/END markers
```

### 5.3 Single-Pass Remediation (`internal/fixes/apply.go`)
```text
SCRIPT BuildApplyScript(plan, ctx):
    vcArgs = ["-a", "\"$DISK\""]

    IF rootPassword.enabled:
        vcArgs += ["--root-password", "file:/secret/rootpw"]
        IF expireOnFirstLogin: vcArgs += ["--run-command", "chage -d 0 root"]

    IF network.enabled:
        write 10-v2v-<iface>.link ([Match] MACAddress=<lower(mac)>, [Link] Name=<iface>)
        vcArgs += ["--mkdir", "/etc/systemd/network", "--upload", "...:10-v2v-<iface>.link"]
        IF network.syncProfiles:
            - if 70-persistent-net.rules contains MAC: backup once, comment matching rule with "#vmfix# "
            - for each ifcfg-* matching HWADDR=<MAC>: backup once, set DEVICE/NAME=<iface>, ONBOOT=yes
            - for each *.nmconnection matching mac-address=<MAC>: backup once, set interface-name=<iface>, chmod 600

    IF fstab.action != "none":
        pull /etc/fstab with virt-cat --ro
        transform with awk:
          - nofail-nonroot: add ",nofail" to non-critical, non-swap entries lacking nofail
          - custom: comment (#vmfix# ), nofail, replace, add (grep -qxF deduplication)
        preserve original backup: test -f /etc/fstab.vmfix.bak || cp -p /etc/fstab /etc/fstab.vmfix.bak
        upload updated /etc/fstab

    IF kernel.enabled:
        verify /boot/vmlinuz-<target> exists
        if grubby exists -> grubby --set-default=/boot/vmlinuz-<target>
        else if grub2-set-default exists -> find menuentry across UEFI + BIOS grub.cfg -> grub2-set-default
        if rebuildInitramfs -> if initramfs lacks virtio_blk (via lsinitrd) -> dracut -f --add-drivers ...

    IF guestAgent.enabled:
        firstboot  -> inject self-cleaning vmfix-firstboot.service (nmcli reload/up/connect + dnf/yum/apt install + enable --now)
        offline-rpm -> --copy-in /qga-rpms -> rpm -Uvh --replacepkgs -> systemctl enable qemu-guest-agent -> cleanup
    ELSE IF network.enabled AND network.activateOnBoot:
        inject net-only self-cleaning vmfix-firstboot.service

    IF selinuxRelabel:
        vcArgs += ["--selinux-relabel"]

    exec virt-customize <vcArgs...>
```

### 5.4 Idempotent Apply & Bulk Worker Pool (`internal/runner/runner.go`)
See [SPEC.md §5](../SPEC.md#5-high-level-pseudocode) and [specs/bulk-idempotency.spec.md](../specs/bulk-idempotency.spec.md) for the exact `ApplyPlan` and `RunBulk` pseudocode.

### 5.5 Live Job Log Streaming (`internal/kube/client.go`, `internal/tui/tui.go`)
See [specs/tui-live-logs.spec.md](../specs/tui-live-logs.spec.md#3-live-log-streaming-pseudocode).

---

## 6. Troubleshooting

| Symptom | Likely Cause | Fix |
| --- | --- | --- |
| Guestfs pod stuck `Pending` on `devices.kubevirt.io/kvm` | Worker nodes don't expose KVM | Add `--no-kvm` (or `use_kvm=false` in CSV) |
| `ImagePullBackOff` on `libguestfs-tools-rhel9` | Disconnected cluster / missing pull secret | Find internal mirror image and pass `--guestfs-image <mirror>` |
| Job fails finding `/disks/disk.img` | Non-standard filename inside `Filesystem` PVC | Run with `--keep-jobs`, inspect mounted `/disks/` directory |
| `refusing to comment out critical mount` | Attempted to comment `/`, `/boot`, `/boot/efi`, or `/usr` | Intended safety guard; pass `forceCriticalFstab: true` in YAML only if certain |
| `AgentConnected` times out (`status=partial`) | Repo unreachable or missing virtio guest-agent channel | Check `/var/log/vmfix-firstboot.log` inside VM, or switch to `offline-rpm` mode |
| Rerun skips a VM you want to re-run | Matching `vmfix.vmops.io/plan-hash` with `status=succeeded` | Pass `--force` or bump `pw_version` in CSV |
| Failed Job deleted before you could inspect it | Default auto-cleanup | Re-run with `--keep-jobs` |
