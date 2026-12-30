# Feature Spec: Remediation Plan & Bulk CSV Schema

> **Source files:** `internal/plan/plan.go`, `internal/plan/csv.go`, `internal/plan/plan_test.go`  
> **Parent spec:** [SPEC.md](../SPEC.md)

## 1. Schema (`vmfix.vmops.io/v1alpha1`, Kind: `RemediationPlan`)

```yaml
apiVersion: vmfix.vmops.io/v1alpha1
kind: RemediationPlan
metadata:
  namespace: string          # optional in file; falls back to -n or kubeconfig context
  vmName: string             # required
options:
  snapshotBefore: bool       # default false (TUI prompts default true)
  restartVM: bool            # default true
  waitForAgent: bool         # default false (true in CSV when install_qga=true)
  agentTimeoutSeconds: int   # default 300
  selinuxRelabel: bool       # default true
  useKVM: bool               # default true
  guestfsImage: string       # optional mirror override
  forceCriticalFstab: bool   # default false
  jobTimeoutSeconds: int     # default 900
fixes:
  rootPassword:
    enabled: bool
    expireOnFirstLogin: bool
    version: string          # optional; bump (e.g. v1 -> v2) to force hash change on rotation
  network:
    enabled: bool
    interfaceName: string    # required if enabled; ^[a-zA-Z0-9._-]+$
    macAddress: string       # optional; auto-detected from VM spec; xx:xx:xx:xx:xx:xx
    syncProfiles: bool       # default true (RHEL 7/8/9 ifcfg/.nmconnection/70-persistent-net.rules)
    activateOnBoot: bool     # default true
  kernel:
    enabled: bool
    targetKernel: string     # required if enabled; ^[a-zA-Z0-9._+\-]+$
    rebuildInitramfs: bool   # default true in CLI/TUI/CSV
  fstab:
    action: string           # none | nofail-nonroot | custom
    edits:                   # required non-empty when action=custom
      - lineNumber: int      # 1-indexed (optional if match set)
        match: string        # substring match (optional if lineNumber set)
        operation: string    # comment | nofail | replace | add
        newLine: string      # required for replace and add (>= 4 whitespace fields for add)
  guestAgent:
    enabled: bool
    mode: string             # firstboot | offline-rpm
    rpmPVC: string           # required when mode=offline-rpm
```

## 2. Validation Rules
1. `metadata.vmName` MUST be non-empty.
2. `network.interfaceName` MUST match `^[a-zA-Z0-9._-]+$`; `network.macAddress` (if set) MUST match `^([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}$`.
3. `kernel.targetKernel` MUST match `^[a-zA-Z0-9._+\-]+$`.
4. `fstab.action=custom` requires at least one edit.
5. Commenting out critical mount points (`/`, `/boot`, `/boot/efi`, `/usr`) MUST fail validation unless `options.forceCriticalFstab=true`.
6. `guestAgent.mode=offline-rpm` requires non-empty `guestAgent.rpmPVC`.
7. Bulk CSV rejects duplicate `namespace/vm_name` pairs across rows and requires a `vm_name` column.

## 3. `PlanHash()` Contract
Computes:
```text
"sha256:" + hex(SHA256(json({ metadata, fixes, selinuxRelabel }))[0:16])
```
- **Included (changes hash):** `metadata`, all `fixes` (including `rootPassword.version`), `options.selinuxRelabel`.
- **Excluded (does NOT trigger rerun):** `jobTimeoutSeconds`, `agentTimeoutSeconds`, `guestfsImage`, `useKVM`, `snapshotBefore`, `restartVM`, `waitForAgent`.

## 4. Bulk CSV Columns
Header names are case-insensitive and order-independent. Lines starting with `#` are ignored.

| Column | Required | Default | Notes |
| --- | --- | --- | --- |
| `namespace` | No | `-n` / context | Required if no default namespace |
| `vm_name` | Yes | — | Must be unique per namespace |
| `interface_name` | No | — | Enables `network` fix when set |
| `mac_override` | No | auto from VM | Overrides VM MAC for `.link` & profile sync |
| `reset_root_pw` | No | `false` | Boolean (`true/false/yes/no/1/0`) |
| `expire_root_pw` | No | `false` | Runs `chage -d 0 root` |
| `pw_version` | No | `""` | Included in `PlanHash` for password rotation |
| `install_qga` | No | `false` | Enables QGA and sets `waitForAgent=true` |
| `qga_mode` | No | `firstboot` | `firstboot` \| `offline-rpm` |
| `qga_rpm_pvc` | Conditional | `""` | Required if `qga_mode=offline-rpm` |
| `kernel` | No | — | Enables kernel rollback when set |
| `rebuild_initramfs` | No | `true` | Only used when `kernel` is set |
| `fstab_action` | No | `none` | `none` \| `nofail-nonroot` |
| `snapshot` | No | `false` | Creates/reuses `VolumeSnapshot` |
| `selinux_relabel` | No | `true` | Passes `--selinux-relabel` |
| `restart_vm` | No | `true` | Restarts VM after remediation |
| `wait_for_agent` | No | follows `install_qga` | Polls `AgentConnected=True` |
| `use_kvm` | No | `true` | Requests `devices.kubevirt.io/kvm: "1"` |
| `guestfs_image` | No | default image | Per-row image mirror override |

## 5. Report CSV Schema
Written incrementally via `ReportWriter`:
```text
namespace,vm_name,pvc,volume_mode,status,plan_hash,changes_applied,snapshot,agent_connected,duration_sec,error
```
Allowed `status` values: `success`, `unchanged`, `skipped`, `dry-run`, `partial`, `failed`, `cancelled`.

## 6. Acceptance Criteria
- Round-trip YAML save/load preserves `RemediationPlan`.
- Changing `jobTimeoutSeconds` does not change `PlanHash()`.
- Changing `pw_version` does change `PlanHash()`.
- Duplicate CSV VM entries return a descriptive error referencing both line numbers.
- `LoadFailedKeysFromReport` returns only `failed`, `partial`, and `cancelled` rows.
