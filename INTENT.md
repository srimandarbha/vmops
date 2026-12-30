# INTENT — `oc-vmfix`

> **Document type:** Intent (Why & What Outcomes)  
> **Companion documents:** [SPEC.md](SPEC.md) · [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) · [docs/VSCODE_SETUP.md](docs/VSCODE_SETUP.md) · [specs/](specs/)  
> **Status:** Active · v0.1.0

---

## 1. Problem Statement

During large-scale **VMware → OpenShift Virtualization** migrations (for example, using Migration Toolkit for Virtualization / Forklift), Linux VMs (RHEL 7, 8, and 9) frequently require manual post-migration remediation before handover to application admins:

1. **Root password recovery ("breaking the root disk"):**
   - Manually setting the VM to paused start strategy in the OpenShift UI.
   - Rebooting and interrupting GRUB via the browser VNC console to inject `rd.break selinux=0`.
   - Remounting `/sysroot` read-write, `chroot /sysroot`, resetting the root password, triggering SELinux relabel, and rebooting again.
2. **Network interface renaming & activation:**
   - Inspecting and fixing `/etc/systemd/network/10-v2v-<iface>.link` (`[Match] MACAddress=...`, `[Link] Name=...`).
   - Reconciling stale RHEL 7/8 `ifcfg-*`, RHEL 8/9 `.nmconnection` keyfiles, or conflicting `/etc/udev/rules.d/70-persistent-net.rules`.
   - Running `nmcli conn reload` and bringing the interface up after reboot.
3. **`/etc/fstab` remediation:**
   - Commenting out unreachable VMware/NFS mounts or adding `nofail` so VMs don't drop into emergency mode on boot.
4. **Kernel rollback:**
   - Switching the default boot kernel to an older installed kernel (across RHEL 7 legacy GRUB / BIOS / UEFI and RHEL 8/9 BLS), ensuring its `initramfs` includes `virtio` drivers.
5. **`qemu-guest-agent` enablement:**
   - Bringing up networking, rebooting, installing `qemu-guest-agent` (via repo/Satellite or offline RPMs), enabling the service, and confirming `AgentConnected=True`.

Doing this VM-by-VM in the OpenShift Web Console is slow, error-prone, non-reproducible, and does not scale to weekend migration waves of 50–200+ VMs.

---

## 2. Intent & Core Design Philosophy

Replace fragile UI/VNC/GRUB automation with a **single `oc` CLI plugin (`oc-vmfix`)** that performs **offline, single-pass, idempotent disk remediation** using `libguestfs-tools` (`virt-customize`) Jobs attached to the VM's boot PVC—while offering three interfaces over one shared engine:

- **Interactive TUI (`oc vmfix <vm>`)** for troubleshooting and one-off VMs with real guest inspection data and live Job log streaming.
- **Declarative YAML/JSON plans (`oc vmfix apply -f plan.yaml`)** for reviewable, change-controlled, line-level edits.
- **Idempotent Bulk CSV mode (`oc vmfix bulk -f vms.csv`)** for migration waves with bounded concurrency, incremental reporting, and safe reruns.

---

## 3. Target Users & Personas

| Persona | Primary Workflow | Key Need |
| --- | --- | --- |
| **Migration / Platform Engineer** | Runs `oc vmfix bulk -f wave-01.csv` across 50–200 migrated VMs | Idempotency, bounded concurrency, dry-run preview, CSV audit report, easy retries |
| **Linux / Virtualization Admin** | Runs `oc vmfix <vm> -n <ns>` interactive TUI for problem VMs | Visual inspection of real `/etc/fstab` & kernels, safe backups, live log streaming |
| **Change / Release Owner** | Reviews `oc vmfix inspect <vm> -o yaml > plan.yaml` before execution | Deterministic diff, pre-change `VolumeSnapshot`, no plaintext passwords in files |
| **Developer / Contributor** | Extends `oc-vmfix` in VS Code with Fable or Gemini Helium | Clear `INTENT.md` + `SPEC.md` + sub-specs so AI-assisted edits stay safe and testable |

---

## 4. Goals

1. **Zero GRUB/VNC scraping:** Modify offline boot PVCs deterministically with `libguestfs-tools`.
2. **PVC compatibility:** Support both `persistentVolumeClaim` and `dataVolume` boot volumes, in both `Block` (`/dev/vda`) and `Filesystem` (`/disks/disk.img`) modes.
3. **Single-pass efficiency:** Combine root password, network, `/etc/fstab`, kernel, `qemu-guest-agent`, and SELinux relabel into one `virt-customize` invocation per VM.
4. **RHEL 7 / 8 / 9 awareness:** Handle legacy `ifcfg-*`, modern `.nmconnection` keyfiles, `70-persistent-net.rules`, BIOS & UEFI `grub.cfg`, BLS vs non-BLS, `yum` vs `dnf`, and `virtio` initramfs checks.
5. **True idempotency:** Re-running the same bulk CSV skips already-remediated VMs (`status=unchanged`) via VM annotations (`vmfix.vmops.io/plan-hash`), reuses matching snapshots, preserves original `.vmfix.bak` backups, deduplicates `/etc/fstab` additions, and skips `qemu-guest-agent` installation when `AgentConnected=True`.
6. **Secret hygiene:** Never store plaintext passwords in CSV files, YAML plans, CLI arguments, or Job logs; always mount passwords from a Kubernetes `Secret` (`file:/secret/rootpw`).
7. **Live observability:** Stream guestfs Job pod logs in real time in the TUI (and on demand via `--stream-logs`).
8. **Offline-friendly, portable Go build:** Single static binary (`CGO_ENABLED=0`, stripped) using minimal dependencies (`client-go`, `api`, `apimachinery`, `pflag`, `yaml.v3`, `golang.org/x/term`), safe for RHEL 7/8/9/10 with zero glibc dependency, plus cross-compilable to Windows (`oc-vmfix.exe`).
9. **Self-contained guestfs image option:** Never assume every upstream `libguestfs-tools` tag includes a usable appliance (e.g., `quay.io/kubevirt/libguestfs-tools:v1.3.1` ships without `/usr/lib64/guestfs` or `supermin`); support custom/internal fixed-appliance images (`hack/Containerfile.guestfs`) via `--guestfs-image`.

---

## 5. Non-Goals (Out of Scope)

- Automating VNC/SPICE graphical console keystrokes or GRUB `rd.break`.
- Supporting `containerDisk`, ephemeral, or boot-from-ISO VMs (no persistent PVC).
- Modifying secondary non-boot data PVCs (only the primary boot disk is targeted).
- Live in-place disk mutation while a VM is running (VMs must be halted so the PVC is detached).
- Storing passwords or sensitive guest credentials in git, CSVs, YAML plans, or VM annotations.
- Replacing MTV / Forklift itself (this plugin remediates VMs *after* MTV migration completes).
- Windows guest remediation in v0.1 (Linux focus: RHEL 7/8/9, with `apt-get` best-effort fallback for QGA).

---

## 6. Constraints & Assumptions

- VMs are migrated and MTV/CDI importer pods have finished releasing the boot PVC.
- Operator has `oc` authenticated and RBAC defined in [deploy/rbac.yaml](deploy/rbac.yaml).
- Cluster can pull `libguestfs-tools` (default `registry.redhat.io/container-native-virtualization/libguestfs-tools-rhel9:latest` or internal mirror via `--guestfs-image`).
- `Filesystem` PVCs use the standard CDI disk path `/disks/disk.img`; `Block` PVCs attach at `/dev/vda`.
- Worker nodes either expose `devices.kubevirt.io/kvm` (default) or operator passes `--no-kvm` (`use_kvm=false` in CSV).
- **Files uploaded without `tar`:** On minimal images like `ubi9/ubi-minimal`, stream disk images via `oc exec -i ... -- sh -c 'cat > /disks/disk.img'` rather than `oc cp`.
- **OKD / non-entitled CRC clusters:** `registry.redhat.io/container-native-virtualization/libguestfs-tools-rhel9` requires Red Hat Registry auth; use `hack/Containerfile.guestfs` to build and push a world-readable fixed-appliance image to the internal registry.
- **No silent failures:** Never swallow `guestfish` mount errors or overwrite prior `succeeded` VM annotations during local validation failures.

---

## 7. Success Criteria

| Metric | Target |
| --- | --- |
| Offline unit verification | `go vet ./...`, `go test -v ./...` (including `bash -n` script validation & fake-cluster runner tests) pass with exit `0` |
| Single VM dry-run safety | `--dry-run` performs zero mutating cluster calls (no VM stop, no Secret, no Snapshot, no Job) |
| Idempotent rerun | Running `oc vmfix bulk -f vms.csv` twice with unchanged inputs reports `status=unchanged` on all succeeded VMs on run 2 |
| Password rotation | Bumping `pw_version` in CSV (or passing `--force`) changes `plan-hash` and re-applies cleanly |
| Crash resilience | Interrupting a bulk run mid-wave preserves every completed VM row in the incrementally flushed report CSV |
| Live TUI feedback | Interactive `oc vmfix <vm>` streams guestfs Job logs line-by-line during both inspect and apply |
| Safety guardrails | Commenting `/`, `/boot`, `/boot/efi`, or `/usr` in `/etc/fstab` is rejected unless `forceCriticalFstab=true` |
