# SPEC — `oc-vmfix` Technical Specification

> **Document type:** Master Specification (How It Works & Contracts)  
> **Companion documents:** [INTENT.md](INTENT.md) · [REBUILD_PROMPT.md](REBUILD_PROMPT.md) · [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) · [docs/VSCODE_SETUP.md](docs/VSCODE_SETUP.md)  
> **Detailed sub-specs:**
> - [specs/remediation-plan.spec.md](specs/remediation-plan.spec.md)
> - [specs/guestfs-fixes.spec.md](specs/guestfs-fixes.spec.md)
> - [specs/bulk-idempotency.spec.md](specs/bulk-idempotency.spec.md)
> - [specs/tui-live-logs.spec.md](specs/tui-live-logs.spec.md)
>
> **Status:** Implemented & hardened · v0.1.0 (PVC + SCC + local fixed-appliance verified; live KubeVirt VM test pending)

---

## 1. Repository & Package Layout

| Path | Responsibility |
| --- | --- |
| `cmd/oc-vmfix/main.go` | `oc` plugin CLI routing (`<vm>`, `inspect`, `apply`, `bulk`, `template`, `version`), flag parsing, password prompt |
| `internal/plan/plan.go` | `RemediationPlan`, `InspectionResult`, validation, critical-mount guard, `PlanHash()`, YAML/JSON I/O, diff summary |
| `internal/plan/csv.go` | Bulk CSV parser/validator, `pw_version`, thread-safe incremental `ReportWriter`, `LoadFailedKeysFromReport` |
| `internal/fixes/inspect.go` | Read-only `guestfish --ro` inspection script (OS, RHEL major, BLS, GRUB path, kernels, fstab, network style, `.link`, `70-persistent-net.rules`, QGA) & marker-based JSON parser |
| `internal/fixes/apply.go` | Single-pass `virt-customize` script builder (root password, `.link`, RHEL 7/8/9 profile & udev sync, idempotent `/etc/fstab`, BIOS/UEFI kernel rollback + `dracut`, QGA firstboot/offline-rpm, SELinux relabel) |
| `internal/kube/client.go` | Typed + dynamic `client-go` wrapper for `VirtualMachine`, `VirtualMachineInstance`, `PersistentVolumeClaim`, `VolumeSnapshot`, `Job`, `Pod/log`, `Secret` |
| `internal/kube/jobs.go` | `BuildGuestfsJob` (`Block` vs `Filesystem`, KVM, Secret & RPM PVC mounts), `BuildPasswordSecret`, `SanitizeName` |
| `internal/runner/runner.go` | `InspectVM`, `ApplyPlan` (idempotency check, QGA skip, stop, snapshot reuse, Job cleanup, live log streaming, restart, annotation write), bounded-concurrency `RunBulk` |
| `internal/tui/tui.go` | Raw-mode interactive TUI (`Select`, `MultiSelect`, `PromptText`, `Confirm`, `ReadPassword`), non-TTY fallbacks, `LiveLogWriter` |
| `deploy/rbac.yaml` | Least-privilege `ClusterRole` manifest (`oc-vmfix-operator`) |
| `examples/vms.csv`, `examples/plan.yaml` | Starter templates |
| `.vscode/` | Recommended extensions, settings, build/test tasks, and debug launch configs |

---

## 2. System Architecture

```mermaid
flowchart TD
    CLI["oc vmfix (cmd/oc-vmfix/main.go)"] --> MODE{Mode}
    MODE -->|"oc vmfix <vm>"| TUI["Interactive TUI (internal/tui)"]
    MODE -->|"oc vmfix inspect <vm>"| INSP["Runner.InspectVM"]
    MODE -->|"oc vmfix apply -f plan.yaml"| APPLY["Runner.ApplyPlan"]
    MODE -->|"oc vmfix bulk -f vms.csv"| BULK["Runner.RunBulk (Worker Pool)"]

    TUI --> INSP
    INSP -->|"guestfish --ro Job"| KUBE["kube.Client"]
    INSP -->|"InspectionResult JSON"| TUI
    TUI -->|"Confirmed RemediationPlan"| APPLY
    BULK -->|"N concurrent workers"| APPLY

    APPLY --> PLAN["plan.PlanHash & Validate"]
    APPLY --> FIX["fixes.BuildApplyScript"]
    APPLY --> KUBE
    KUBE -->|"VM/VMI/PVC/Snapshot/Secret/Job/Pod logs"| OCP["OpenShift Virtualization"]
    BULK -->|"Flush row per VM"| CSV["ReportWriter (results.csv)"]
```

---

## 3. CLI Contract

Binary name on `$PATH`: `oc-vmfix` (invoked via `oc vmfix ...`).

### Subcommands
| Command | Purpose |
| --- | --- |
| `oc vmfix <vm-name> [flags]` | Default interactive TUI (with live inspect + apply log streaming) when no fix flags are set; direct non-interactive apply when fix flags are supplied |
| `oc vmfix inspect <vm-name> [flags]` | Read-only inspection; outputs `text`, `json`, or `yaml` (plan template) |
| `oc vmfix apply -f <plan.yaml> [flags]` | Applies a single YAML/JSON `RemediationPlan` |
| `oc vmfix bulk -f <vms.csv> [flags]` | Runs bounded-concurrency idempotent batch remediation with incremental CSV report |
| `oc vmfix template [csv\|yaml]` | Prints a starter CSV or YAML plan to stdout |
| `oc vmfix version` | Prints `oc-vmfix <version>` |

### Common Flags
- `-n, --namespace string` — Target namespace (defaults to current kubeconfig context)
- `--kubeconfig string` — Explicit kubeconfig path
- `--guestfs-image string` — Override `libguestfs-tools` image (default `registry.redhat.io/container-native-virtualization/libguestfs-tools-rhel9:latest`; see `hack/Containerfile.guestfs` for building a self-contained fixed-appliance image)
- `--service-account string` — ServiceAccount name for guestfs Job pods
- `--privileged` — Set `securityContext.privileged=true` on the guestfs container (only when required by cluster SCC/KVM)
- `--dry-run` — Print resolved PVC/MAC/plan summary and generated script; perform zero mutating cluster calls
- `--keep-jobs` — Retain temporary guestfs Jobs for debugging
- `--no-kvm` — Do not request `devices.kubevirt.io/kvm: "1"`
- `--force` — Bypass `vmfix.vmops.io/plan-hash` skip, QGA skip, and snapshot reuse
- `--stream-logs` — Stream guestfs Job pod logs live (automatic in interactive TUI)
- `--password-secret string` — Existing Secret name containing key `rootpw`
- `--password-file string` — Local file containing root password (trailing `\r\n` stripped)

### Mode-Specific Flags
- **Single VM (`oc vmfix <vm>`):** `--reset-root-password`, `--expire-root-password`, `--interface`, `--mac`, `--kernel`, `--rebuild-initramfs` (default `true`), `--fstab-action` (`none`|`nofail-nonroot`), `--install-qga`, `--qga-mode` (`firstboot`|`offline-rpm`), `--qga-rpm-pvc`, `--snapshot-before`, `--no-selinux-relabel`, `--no-restart`, `--wait-for-agent`, `--skip-inspect`, `--save-plan`
- **Inspect:** `-o, --output` (`text`|`json`|`yaml`), `--restart` (default `true`)
- **Bulk:** `-f, --file`, `--concurrency` (default `4`), `--report` (default `vmfix-report-<timestamp>.csv`), `--retry-failed <results.csv>`, `--fail-on-partial`

---

## 4. Cluster Resource & Annotation Contract

### Boot PVC Resolution (`internal/kube/client.go`)
1. Pick disk with lowest `bootOrder` (excluding `cdrom`); if none have `bootOrder`, pick the first non-`cdrom` disk.
2. Match volume by name and resolve either `persistentVolumeClaim.claimName` or `dataVolume.name`.
3. Resolve primary MAC strictly from `interfaces[0].macAddress` (never silently fall back to a secondary NIC on multi-NIC VMs; leave empty so operator must supply `--mac` / `mac_override`).
4. Read PVC `spec.volumeMode`:
   - `Block` → `volumeDevices` at `/dev/vda`
   - `Filesystem` (default if nil) → `volumeMounts` at `/disks`, default disk path `/disks/disk.img` (auto-discovers a single `*.img`/`*.raw`/`*.qcow2` if `/disks/disk.img` is absent)

### VM Stop / Start Contract
- If `spec.running` is set and `spec.runStrategy` is empty → patch `{"spec":{"running":false|true}}`.
- Otherwise → patch `{"spec":{"runStrategy":"Halted"}}` on stop and restore previous `runStrategy` (default `"Always"` if previous was `""` or `"Halted"`) on start.
- Poll `VirtualMachineInstance` until `404 NotFound` (5-minute timeout).

### Labels & Annotations
| Key | Placed On | Value |
| --- | --- | --- |
| `app.kubernetes.io/managed-by` | Job, Secret, VolumeSnapshot | `oc-vmfix` |
| `vmfix.vmops.io/plan-hash` | `VirtualMachine` annotation | `sha256:<first 16 bytes hex>` |
| `vmfix.vmops.io/status` | `VirtualMachine` annotation | `succeeded` \| `partial` \| `failed` |
| `vmfix.vmops.io/last-applied` | `VirtualMachine` annotation | RFC3339 UTC timestamp |
| `vmfix.vmops.io/plan-hash` | `VolumeSnapshot` label & Job annotation | `<hash without sha256: prefix>` (label) / full hash (annotation) |
| `vmfix.vmops.io/vm` | Job label | `<vmName>` (used by `DeleteJobsByVM`) |
| `vmfix.vmops.io/job` | Job Pod template label | `<jobName>` (used to locate pod logs) |

---

## 5. High-Level Pseudocode

```text
FUNCTION ApplyPlan(ctx, plan, opts):
    IF Validate(plan) fails -> RETURN status="failed"
    IF NOT plan.HasChanges() -> RETURN status="skipped"

    hash <- plan.PlanHash()   // SHA-256(metadata, fixes, selinuxRelabel)
    vmInfo <- GetVMInfo(plan.namespace, plan.vmName)  // resolves BootPVC, VolumeMode, PrimaryMAC, Annotations

    IF NOT opts.Force AND NOT opts.DryRun:
        IF vmInfo.annotations["plan-hash"] == hash AND vmInfo.annotations["status"] == "succeeded":
            RETURN status="unchanged"

    effective <- copy(plan)
    IF effective.fixes.guestAgent.enabled AND NOT opts.Force:
        IF IsAgentConnected(vmInfo.namespace, vmInfo.name):
            effective.fixes.guestAgent.enabled <- false
            IF NOT effective.HasChanges():
                SetVMAnnotations(hash, "succeeded", nowUTC)
                RETURN status="unchanged"

    script <- BuildApplyScript(effective, diskPath, resolvedMAC)
    IF opts.DryRun:
        PRINT Summary + script
        RETURN status="dry-run"

    IF effective.fixes.rootPassword.enabled AND opts.PasswordSecret == "":
        tempSecret <- CreateSecret(rootpw = opts.Password)
        DEFER DeleteSecret(tempSecret)

    IF IsVMIRunning(vmInfo):
        StopVM(vmInfo)  // wait until VMI NotFound

    IF effective.options.snapshotBefore:
        existing <- FindVolumeSnapshotByPlanHash(vmInfo.BootPVC, hash)
        IF existing != "" AND NOT opts.Force:
            snapshot <- existing
        ELSE:
            snapshot <- CreateVolumeSnapshot(vmInfo.BootPVC, label plan-hash=hash) // wait readyToUse

    DeleteJobsByVM(vmInfo.namespace, vmInfo.name)  // refuses if Status.Active > 0
    annotateOnFailure <- true                      // NEVER clobber prior succeeded annotations before this point
    job <- BuildGuestfsJob(vmInfo.BootPVC, vmInfo.VolumeMode, script, useKVM, secretName, rpmPVC, serviceAccount, privileged)
    DEFER DeleteJob(job) IF NOT opts.KeepJobs

    logs, err <- RunJobAndCollectLogs(job, streamOut = opts.StreamWriter)
    IF err != nil:
        SetVMAnnotations(hash, "failed", nowUTC)
        RETURN status="failed"

    IF effective.options.restartVM:
        StartVM(vmInfo)
        IF effective.options.waitForAgent:
            IF WaitForGuestAgent(timeout) times out:
                SetVMAnnotations(hash, "partial", nowUTC)
                RETURN status="partial"

    SetVMAnnotations(hash, "succeeded", nowUTC)
    RETURN status="success"
```

---

## 6. Security & Safety Requirements

1. Root password MUST arrive via Kubernetes `Secret` (`file:/secret/rootpw`), be stripped of trailing `\r\n` into `$WORKDIR/rootpw` (`chmod 600`), and NEVER appear in CLI flags, Job `args`, CSV files, YAML plans, or logs.
2. Temporary Secrets created by the plugin MUST be deleted via `defer` regardless of Job outcome.
3. Critical `/etc/fstab` mounts (`/`, `/boot`, `/boot/efi`, `/usr`) MUST NOT be commented out unless `forceCriticalFstab=true`.
4. Pre-change backups (`*.vmfix.bak`) MUST be created only if absent (`test -f <bak> || cp -p <orig> <bak>`).
5. NetworkManager keyfiles (`*.nmconnection`) MUST retain mode `0600`.
6. All shell interpolations for user-supplied strings MUST use single-quote escaping (`shellQuote`).
7. VM annotation patches MUST use `encoding/json.Marshal` (no hand-built JSON strings).
8. `SetVMAnnotations` MUST NOT overwrite a prior `succeeded` status when local validation, `GetVMInfo`, or active-Job checks fail.
9. `DeleteJobsByVM` MUST refuse to delete any Job with `Status.Active > 0`.
10. Guestfs image builds (`hack/Containerfile.guestfs`) MUST run `chmod -R a+rX` on the fixed appliance so OpenShift `restricted-v2` random UIDs can read it.

---

## 7. Implementation Plan & Roadmap

| Phase | Scope | Status |
| --- | --- | --- |
| **Phase 1 — Core Engine** | `go.mod`, `RemediationPlan`, CSV parser, `guestfs` inspect/apply builders, `kube.Client` (`Block` & `Filesystem`), `Runner`, unit tests | Done |
| **Phase 2 — Interactive TUI** | Raw-mode arrow/checkbox menus, masked password entry, `/etc/fstab` line picker, kernel picker, diff preview, non-TTY fallback | Done |
| **Phase 3 — Idempotency & Live Logs** | `PlanHash`, `pw_version`, VM annotations, snapshot reuse, `fstab` backup/add guards, QGA skip, incremental `ReportWriter`, `--retry-failed`, `LiveLogWriter` | Done |
| **Phase 4 — RHEL 7/8/9 Awareness** | `VERSION_ID`/major detection, `networkConfigStyle`, `ifcfg-*` & `.nmconnection` sync, `70-persistent-net.rules` commenting, BIOS & UEFI `grub.cfg` fallback | Done |
| **Phase 5 — Spec & DevX** | `INTENT.md`, `SPEC.md`, `specs/*.spec.md`, `docs/`, `deploy/rbac.yaml`, `.vscode/` | Done |
| **Phase 6 — Live Cluster Validation** | Test `--dry-run`, `inspect`, single migrated RHEL 7/8/9 VM, rerun idempotency, and small bulk CSV wave on a non-prod OpenShift Virtualization cluster | Pending |
| **Phase 7 — Optional Enhancements** | Ubuntu `netplan` support, custom `Filesystem` disk filename discovery (`*.img`/`*.raw`/`*.qcow2`), GitHub Actions CI + cross-platform release builds | Backlog |
