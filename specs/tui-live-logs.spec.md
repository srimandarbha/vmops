# Feature Spec: Interactive TUI & Live Log Streaming

> **Source files:** `internal/tui/tui.go`, `internal/kube/client.go`, `cmd/oc-vmfix/main.go`  
> **Parent spec:** [SPEC.md](../SPEC.md)

## 1. Interactive TUI Flow (`oc vmfix <vm> -n <ns>`)

1. Run read-only inspection (`Runner.InspectVM`) while streaming logs through `LiveLogWriter` (skip if `--skip-inspect` or `--dry-run`).
2. Print VM summary header:
   - `VM`, `Boot PVC (volumeMode)`, `MAC`
   - `OS` (pretty name, `osMajorVersion`, `SELinux`)
   - `Kernel` (default kernel, `usesBLS`, count, `grubConfigPath`)
   - `NetCfg` (`networkConfigStyle`, `ifcfg` count, `nmconnection` count)
   - Warning if `/etc/udev/rules.d/70-persistent-net.rules` exists
   - `QGA` (`installed`, `enabled`) and existing `.link` file count
3. `MultiSelect` actions (defaults checked: root password, network, QGA):
   - Reset root password
   - Fix network interface rename (`10-v2v-<iface>.link`)
   - Modify `/etc/fstab` entries
   - Switch default boot kernel (rollback to older kernel)
   - Install & enable `qemu-guest-agent`
4. Collect inputs per selected fix:
   - **Root password:** hidden `ReadPassword` + confirmation + `chage -d 0 root` prompt
   - **Network:** interface name (default `ens192`), MAC (pre-filled from VM spec), `syncProfiles` (default `Y`), `activateOnBoot` (default `Y`)
   - **`/etc/fstab`:** `nofail-nonroot`, interactive line-by-line picker (with `[CRITICAL]` tags and double-confirm before commenting critical mounts), add new entry, or skip
   - **Kernel:** radio `Select` populated from `InspectionResult.Kernels` (current default labeled), plus `rebuildInitramfs` (default `Y`)
   - **`qemu-guest-agent`:** `firstboot` vs `offline-rpm` (prompts for RPM PVC), `waitForAgent` (default `Y`)
5. Safety options: `SnapshotBefore` (default `Y`), `SelinuxRelabel` (default `Y`), `RestartVM` (default `Y`).
6. Validate plan and print `Plan.Summary(...)`.
7. Optionally save YAML via `--save-plan <path>`.
8. Require explicit `Confirm` (default `N`) before stopping the VM or mutating any disk.
9. Stream live remediation Job logs via `LiveLogWriter`.

## 2. Terminal Handling & Non-TTY Fallback
- Uses `golang.org/x/term` raw mode when `os.Stdin` is a terminal:
  - `Up`/`Down` or `j`/`k` move cursor
  - `Space` toggles checkboxes (`MultiSelect`)
  - `Enter` confirms selection
  - `Ctrl-C` cancels cleanly
  - Always restores terminal state via `defer term.Restore(...)`
- Falls back automatically to numbered line prompts when `os.Stdin` is not a TTY (CI/pipes).

## 3. Live Log Streaming Pseudocode

```text
FUNCTION RunJobAndCollectLogs(ctx, job, timeout, streamOut):
    created = CreateJob(job)
    streamStarted = false

    LOOP until timeout or ctx.Done:
        IF streamOut != nil AND NOT streamStarted:
            IF job pod phase IN {Running, Succeeded, Failed}:
                streamStarted = true
                GO streamJobPodLogs(Follow: true) -> io.MultiWriter(&logBuf, streamOut)

        cur = GetJob(created)
        IF cur.Status.Succeeded > 0 -> BREAK (ok)
        IF cur.Status.Failed > 0    -> BREAK (jobErr)
        SLEEP 2s

    WAIT up to 5s for stream goroutine to drain
    IF logBuf is empty:
        fallback to non-follow GetLogs() and write to streamOut
    RETURN logBuf, jobErr
```

## 4. `LiveLogWriter` Color Formatting
- Borders: `┌─ Live Logs: <title> ...` and `└─ Stream finished (OK|ERROR) ...`
- Line prefix: `│ `
- Highlighting:
  - Red: lines containing `ERROR`, `FATAL`, or `FAILED`
  - Yellow: lines containing `WARN`
  - Green: lines containing `[vmfix]`
  - Dim: standard output

## 5. Acceptance Criteria
- Pressing `Ctrl-C` during a raw-mode menu restores the terminal cleanly.
- Password characters are never echoed on TTY stdin.
- `--stream-logs` enables `LiveLogWriter` on non-interactive `oc vmfix <vm>` and `oc vmfix apply`.
- Interactive TUI always streams live logs for both inspect and apply phases (unless `--dry-run` or `--skip-inspect`).
