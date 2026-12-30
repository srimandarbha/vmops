# oc-vmfix

An `oc` plugin for automating post-migration remediation on **OpenShift Virtualization** (KubeVirt) Linux VMs coming from VMware—without manual paused-boot / GRUB `rd.break` / VNC console work.

It uses **offline `libguestfs-tools` (`virt-customize`) Jobs** attached directly to the VM's boot PVC (both `Block` and `Filesystem` volume modes) so fixes run reliably in a single disk pass.

## Documentation & Spec-Based Development

| Document | Purpose |
| --- | --- |
| [INTENT.md](INTENT.md) | Problem statement, goals, non-goals, constraints, and success criteria |
| [SPEC.md](SPEC.md) | Master technical specification, CLI/API contracts, high-level pseudocode, roadmap |
| [REBUILD_PROMPT.md](REBUILD_PROMPT.md) | Turnkey copy-paste prompt to rebuild `oc-vmfix` from scratch in VS Code with Fable or Gemini Helium |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Comprehensive guide: prerequisites, usage, full pseudocode, troubleshooting |
| [docs/VSCODE_SETUP.md](docs/VSCODE_SETUP.md) | VS Code setup & spec-driven workflow for **Fable** or **Gemini Helium** |
| [specs/](specs/) | Modular feature specs (`remediation-plan`, `guestfs-fixes`, `bulk-idempotency`, `tui-live-logs`) |
| [deploy/rbac.yaml](deploy/rbac.yaml) | Ready-to-apply `ClusterRole` manifest |
| [hack/Containerfile.guestfs](hack/Containerfile.guestfs) | Self-contained CentOS Stream 9 fixed-appliance guestfs image recipe |

## Features

- **Interactive TUI (`oc vmfix <vm>`)**: Inspects the guest disk read-only first (with live streamed logs), then presents menus populated with the VM's real `/etc/fstab` entries, installed kernels, MAC address, and `qemu-guest-agent` status—and streams live remediation Job logs in a formatted panel.
- **Bulk CSV mode (`oc vmfix bulk -f vms.csv`)**: **Idempotent** wave remediation with bounded concurrency, upfront validation, dry-run preview, incremental CSV report flushing, `--retry-failed`, `--force`, and shared hidden password prompt (or existing Secret).
- **YAML/JSON plans (`oc vmfix apply -f plan.yaml`)**: Export, review, version-control, and apply exact per-VM remediation plans (including line-level `/etc/fstab` edits).
- **Remediation modules (combined into one `virt-customize` pass)**:
  - **Root password reset** via temporary Kubernetes `Secret` (never in CLI args or Job logs), with optional `chage -d 0 root`.
  - **Network interface rename** writing `/etc/systemd/network/10-v2v-<iface>.link` using the VM's MAC address (or an override), plus optional first-boot `nmcli` activation.
  - **`/etc/fstab` edits** with automatic `/etc/fstab.vmfix.bak` backup: `nofail-nonroot`, or custom `comment` / `nofail` / `replace` / `add` edits (with guardrails against commenting `/`, `/boot`, `/boot/efi`, or `/usr`).
  - **Kernel rollback** via `grubby --set-default` (BLS / RHEL 8–9) or `grub2-set-default` (RHEL 7), with optional `initramfs` check/rebuild for `virtio_blk`/`virtio_scsi`/`virtio_pci`/`virtio_net`.
  - **`qemu-guest-agent` install** via either a self-cleaning `firstboot` systemd unit (`dnf`/`yum`/`apt-get`) or an `offline-rpm` PVC bundle for air-gapped environments, plus optional wait for `AgentConnected=True`.
  - **Safety**: Optional `VolumeSnapshot` before disk mutation, `--dry-run` preview, and `--selinux-relabel`.

## Build & Install

```bash
make build          # static Linux amd64 binary (CGO_ENABLED=0, stripped, safe for RHEL 7/8/9/10)
make build-windows  # Windows amd64 binary (bin/oc-vmfix.exe)
make test
make install        # installs bin/oc-vmfix to /usr/local/bin
```

On Windows 11 PowerShell (building natively with Go 1.24+):

```powershell
$env:CGO_ENABLED="0"
go build -trimpath -ldflags="-s -w" -o bin\oc-vmfix.exe .\cmd\oc-vmfix
```

Place `oc-vmfix` (or `oc-vmfix.exe` on Windows) on your `PATH`; `oc` discovers it automatically as `oc vmfix`. On RHEL 8, only `openshift-clients` (`oc`) and `ca-certificates` are needed at runtime (no `libguestfs-tools`, `virtctl`, Python, or Go on the jumpbox).

## Usage

### 1. Interactive TUI (single VM)

```bash
oc vmfix web-01 -n app-prod
# Optional flags: --guestfs-image <mirrored-image> --no-kvm --save-plan web-01.plan.yaml
```

### 2. Non-interactive single VM

```bash
oc vmfix web-01 -n app-prod \
  --reset-root-password \
  --expire-root-password \
  --interface ens192 \
  --kernel 5.14.0-362.8.1.el9_3.x86_64 \
  --fstab-action nofail-nonroot \
  --install-qga \
  --snapshot-before \
  --wait-for-agent
```

### 3. Read-only inspect / export YAML plan

```bash
oc vmfix inspect web-01 -n app-prod
oc vmfix inspect web-01 -n app-prod -o json
oc vmfix inspect web-01 -n app-prod -o yaml > web-01.plan.yaml
```

### 4. Apply a YAML/JSON plan

```bash
oc vmfix apply -f examples/plan.yaml --dry-run
oc vmfix apply -f examples/plan.yaml --password-secret rootpw-secret
```

### 5. Bulk CSV mode (Idempotent)

Generate a starter CSV with `oc vmfix template csv > vms.csv` (see [examples/vms.csv](examples/vms.csv)), then run:

```bash
# Preview every planned fix and generated guestfs script
oc vmfix bulk -f vms.csv --dry-run

# Run up to 4 VMs at a time and flush results incrementally
oc vmfix bulk -f vms.csv --concurrency 4 --report results.csv

# Re-running the same CSV skips already-succeeded VMs (status=unchanged)
oc vmfix bulk -f vms.csv --concurrency 4 --report results-rerun.csv

# Retry only failed/partial/cancelled VMs from a prior report
oc vmfix bulk -f vms.csv --retry-failed results.csv

# Force re-application even when the VM plan-hash annotation already succeeded
oc vmfix bulk -f vms.csv --force
```

#### How idempotency works
- **Cluster-level plan hash:** Each VM receives `vmfix.vmops.io/plan-hash`, `vmfix.vmops.io/status`, and `vmfix.vmops.io/last-applied` annotations. Re-running the same CSV skips VMs whose hash already succeeded (`status=unchanged`). Bump `pw_version` in CSV (or pass `--force`) to rotate passwords intentionally.
- **Snapshot reuse & cleanup:** `VolumeSnapshot` objects are labeled with the plan hash and reused on retries; leftover `vmfix` Jobs for the same VM are cleaned up before retrying.
- **Guest-level safety:** `/etc/fstab.vmfix.bak` preserves the original pre-vmfix backup, `fstab` `add` lines are deduplicated (`grep -qxF`), `nofail` avoids duplicates, and `qemu-guest-agent` install is skipped if `AgentConnected=True` is already reported.
- **Incremental report flushing:** Each VM row is written and flushed to the report CSV immediately when finished so interrupted batches keep their progress.

Passwords are never stored in CSV files—provide `--password-secret`, `--password-file`, or enter the password once at the masked prompt.

### Live Log Streaming
- Enabled automatically during interactive TUI runs (`oc vmfix <vm>`).
- Pass `--stream-logs` on non-interactive `oc vmfix <vm> ...` or `oc vmfix apply -f plan.yaml` runs to stream guestfs Job output live in a formatted panel.

## Required RBAC

The user running `oc vmfix` needs permissions in the target namespace(s) for:
- `virtualmachines` (`kubevirt.io`): `get`, `patch` (stop/start and `vmfix.vmops.io/*` annotations)
- `virtualmachineinstances` (`kubevirt.io`): `get`
- `persistentvolumeclaims`: `get`
- `jobs` (`batch`): `create`, `get`, `list`, `delete`
- `pods` and `pods/log`: `list`, `get`
- `secrets`: `create`, `delete` (only if not using `--password-secret`)
- `volumesnapshots` (`snapshot.storage.k8s.io`): `create`, `get`, `list` (only if using `--snapshot-before`)

## Notes

- **Guestfs image**: Defaults to `registry.redhat.io/container-native-virtualization/libguestfs-tools-rhel9:latest`. In disconnected clusters, pass `--guestfs-image` (or set `guestfsImage` in YAML/CSV) pointing to your internal mirror.
- **No nested KVM**: Pass `--no-kvm` (or `use_kvm=false` in CSV) if worker nodes do not expose `devices.kubevirt.io/kvm`.

## Local Laptop Testing (`hack/`)

- **Fast QCOW2 overlay test (no cluster, ~1 GiB RAM):** `./hack/test-qcow2-local.sh /path/to/centos9.qcow2` (tests `.link`, `/etc/fstab` dedup & `.vmfix.bak` preservation, SELinux relabel, and double-run idempotency against a throwaway overlay).
- **Lightweight `kind` + KubeVirt + CDI cluster (~3–4 GiB RAM):** `./hack/setup-kind-kubevirt.sh` (recommended over CRC on 15 GiB RAM laptops), and `./hack/teardown-kind-kubevirt.sh` to delete it.
