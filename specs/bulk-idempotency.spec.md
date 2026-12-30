# Feature Spec: Bulk CSV Mode & Idempotency

> **Source files:** `internal/runner/runner.go`, `internal/kube/client.go`, `internal/plan/csv.go`, `internal/runner/runner_test.go`  
> **Parent spec:** [SPEC.md](../SPEC.md)

## 1. Objectives
1. Safe repeated runs of `oc vmfix bulk -f vms.csv` without unnecessary VM downtime, duplicate snapshots, or overwritten backups.
2. Controlled parallelism (`--concurrency N`) so storage and worker nodes are not saturated.
3. Crash-safe reporting via incremental CSV writes flushed per VM.
4. Easy recovery via `--retry-failed <results.csv>`.

## 2. Two-Layer Idempotency Model

### Layer A — Cluster State (VM Annotations & Labels)
- Before stopping a VM, `ApplyPlan` computes `planHash := p.PlanHash()` and compares with:
  - `vmfix.vmops.io/plan-hash`
  - `vmfix.vmops.io/status`
- Decision table:

| Condition | Result | Downtime? |
| --- | --- | --- |
| `hash matches` AND `status == "succeeded"` AND `!force` | `status=unchanged` (skip immediately) | No |
| `hash differs` (e.g., new kernel or bumped `pw_version`) | Apply remediation | Yes |
| `status` is `failed` / `partial` / missing | Apply / retry remediation | Yes |
| `--force` passed | Always apply remediation | Yes |
| QGA enabled, `AgentConnected=True`, `!force` | Drop QGA fix from effective plan; if nothing else remains, mark `succeeded` & return `unchanged` | No (if nothing else left) |
| `snapshotBefore=true`, snapshot labeled `vmfix.vmops.io/plan-hash=<short>` exists for PVC, `!force` | Reuse existing snapshot | — |

### Layer B — Guest State (Safe Re-execution)
- `.link` write overwrites with identical content.
- `*.vmfix.bak` backups are created only once (`test -f <bak> || cp -p`).
- `fstab` `nofail` / `nofail-nonroot` skips entries already containing `nofail`.
- `fstab` `add` deduplicates via `grep -qxF`.
- `fstab` `comment` and `70-persistent-net.rules` commenting skip lines already starting with `#`.
- `grubby --set-default` and `lsinitrd`→`dracut` checks are naturally idempotent.
- `vmfix-firstboot.service` removes itself after succeeding.

## 3. Worker Pool Pseudocode (`RunBulk`)

```text
FUNCTION RunBulk(ctx, plans, concurrency, reportWriter):
    clamp concurrency to [1, len(plans)]
    results = array[len(plans)]
    push indices 0..len(plans)-1 into buffered channel `jobs`
    close(jobs)

    SPAWN concurrency worker goroutines:
        FOR idx IN jobs:
            IF ctx.Err() != nil:
                row = cancelled row with plan.PlanHash()
            ELSE:
                row = ApplyPlan(ctx, plans[idx])
            results[idx] = row
            IF reportWriter != nil:
                mutex-lock -> write row -> flush CSV writer

    WAIT for all workers
    RETURN results
```

## 4. Retry Semantics (`--retry-failed <results.csv>`)
1. Parse `vms.csv` normally (preserving full validation).
2. Read previous report CSV and collect `namespace/vm_name` keys where `status ∈ {failed, partial, cancelled}`.
3. Filter the parsed plan slice to only those keys.
4. Execute with the same worker pool and write a new report file.

## 5. Concurrency & Failure-Safety Guards
- **Active-Job refusal:** `DeleteJobsByVM` checks `j.Status.Active > 0` and returns an error instead of deleting another operator's running remediation Job.
- **No annotation clobbering:** `ApplyPlan` only sets `annotateOnFailure = true` after validation, `GetVMInfo`, idempotency checks, `BuildApplyScript`, and active-Job checks succeed.
- **Thread-safe logging:** `Runner.logf` protects writes with `logMu sync.Mutex` so concurrent workers don't interleave log lines.
- **CI exit code:** `--fail-on-partial` causes `oc vmfix bulk` to exit non-zero when `partial > 0`.
- **SELinux warning:** Emit a warning log if `selinuxRelabel=false` is combined with a `firstboot` unit.

## 6. Acceptance Criteria
- Re-running `ApplyPlan` on a VM annotated with matching `plan-hash` and `status=succeeded` returns `unchanged` without stopping the VM or creating Jobs/Secrets.
- `ApplyPlan` with `install_qga` as the only fix on a VM with `AgentConnected=True` returns `unchanged` with `agent_connected=true`.
- Local validation failures do NOT overwrite an existing `vmfix.vmops.io/status: succeeded` annotation.
- `ApplyPlan` and `DeleteJobsByVM` refuse to touch a VM that already has an active `oc-vmfix` Job (`Status.Active > 0`).
- Interrupting a batch mid-run preserves every completed row in the output CSV.
- Bulk exit code is non-zero when `failed > 0` (and when `partial > 0` with `--fail-on-partial`).
