# Turnkey Rebuild Prompt — `oc-vmfix` (Spec-Driven Development)

Use this document on **any fresh VS Code machine** with **Fable** or **Gemini Helium** to rebuild or extend `oc-vmfix` cleanly from scratch with zero drift from the verified intent, specs, and production lessons learned.

---

## Step 1: Copy These Spec Files Into the New Workspace
Ensure the following files exist before invoking the AI coding assistant:

```text
INTENT.md
SPEC.md
specs/remediation-plan.spec.md
specs/guestfs-fixes.spec.md
specs/bulk-idempotency.spec.md
specs/tui-live-logs.spec.md
deploy/rbac.yaml
hack/Containerfile.guestfs
```

---

## Step 2: Paste This Prompt Into Fable or Gemini Helium

```text
Build the `oc-vmfix` OpenShift Virtualization CLI plugin (`oc vmfix`) in Go using
spec-driven development.

Read these documents FIRST and treat them as the source of truth:
1. INTENT.md
2. SPEC.md
3. specs/remediation-plan.spec.md
4. specs/guestfs-fixes.spec.md
5. specs/bulk-idempotency.spec.md
6. specs/tui-live-logs.spec.md
7. deploy/rbac.yaml
8. hack/Containerfile.guestfs

Strict implementation rules:
- Use Go 1.24+ with ONLY these minimal direct dependencies:
  k8s.io/client-go, k8s.io/api, k8s.io/apimachinery,
  github.com/spf13/pflag, gopkg.in/yaml.v3, golang.org/x/term.
  Do NOT add Cobra, Bubble Tea, or other heavy frameworks.
- Keep package layout exactly as specified in SPEC.md §1:
  cmd/oc-vmfix/main.go
  internal/plan/{plan.go,csv.go,plan_test.go}
  internal/fixes/{inspect.go,apply.go,fixes_test.go}
  internal/kube/{client.go,jobs.go,kube_test.go}
  internal/runner/{runner.go,runner_test.go}
  internal/tui/tui.go
- Implement ALL 5 CLI modes:
  1. `oc vmfix <vm>` (interactive TUI with live log streaming; direct flag mode when fix flags are passed)
  2. `oc vmfix inspect <vm> -o text|json|yaml`
  3. `oc vmfix apply -f <plan.yaml>`
  4. `oc vmfix bulk -f <vms.csv> --concurrency N --report results.csv --retry-failed <csv> --fail-on-partial`
  5. `oc vmfix template [csv|yaml]` and `oc vmfix version`
- Enforce every hardening & security rule learned during audit and OKD/CRC testing:
  1. Root password ONLY via Secret (`file:/secret/rootpw`), stripped of CR/LF into
     `$WORKDIR/rootpw` (`chmod 600`) inside the Job; delete temp Secrets via defer.
  2. NEVER swallow `guestfish --ro` errors with `|| true`; fail loudly with stderr
     if neither /etc/os-release nor /etc/fstab is read.
  3. Auto-discover a single *.img/*.raw/*.qcow2 under /disks/ when /disks/disk.img is absent.
  4. Support RHEL 7 / 8 / 9: `10-v2v-<iface>.link` (lowercased MAC), optional sync of
     `70-persistent-net.rules` (comment matching MAC), `ifcfg-*` (HWADDR match),
     and `.nmconnection` (mac-address match + `chmod 600`), with one-time `*.vmfix.bak`
     backups; kernel rollback via `grubby --set-default`, fallback `grub2-set-default`
     scanning both UEFI (`/boot/efi/EFI/redhat/grub.cfg`, `/boot/efi/EFI/*/grub.cfg`)
     and BIOS (`/boot/grub2/grub.cfg`), plus `lsinitrd` -> `dracut` virtio_blk check.
  5. `vmfix-firstboot.service` MUST order `After=NetworkManager.service` (NOT
     `network-online.target`) and retry package install 3 times (10s backoff) so
     `nmcli` runs before repo access.
  6. `offline-rpm` mode MUST search recursively with `find /qga-rpms -type f -name '*.rpm'`.
  7. `PlanHash()` (SHA-256 truncated to 16 bytes hex) covers metadata, fixes
     (including `pw_version`), and `selinuxRelabel`, excluding timeouts/image/KVM.
  8. Two-layer idempotency: skip matching `vmfix.vmops.io/plan-hash` + `succeeded`
     (`status=unchanged`) unless `--force`; skip QGA when `AgentConnected=True`;
     reuse matching VolumeSnapshot; preserve original `/etc/fstab.vmfix.bak`;
     deduplicate `fstab` `add` lines with `grep -qxF`.
  9. NEVER clobber a prior `succeeded` annotation when validation, `GetVMInfo`,
     script build, or active-Job checks fail.
  10. `DeleteJobsByVM` MUST refuse to delete any Job with `Status.Active > 0`.
  11. `GetVMInfo` reads PrimaryMAC strictly from `interfaces[0].macAddress`.
  12. `SetVMAnnotations` builds JSON patches with `encoding/json.Marshal`.
  13. Protect `Runner.logf` with a mutex for concurrent bulk runs.
  14. Expose `--service-account`, `--privileged`, `--no-kvm`, `--guestfs-image`,
      `--keep-jobs`, `--stream-logs`, `--force`, and `--fail-on-partial`.
  15. Stream pod logs live (`Follow: true`) in `RunJobAndCollectLogs` and render
      them in `tui.LiveLogWriter` with colored `[vmfix]`/`WARN`/`ERROR` lines.
  16. Support static cross-platform builds in Makefile:
      - `make build`: `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 -ldflags="-s -w"`
        (zero glibc dependency for RHEL 7/8/9/10)
      - `make build-windows`: `CGO_ENABLED=0 GOOS=windows GOARCH=amd64 -ldflags="-s -w" -o bin/oc-vmfix.exe`
  17. For OKD/disconnected clusters where `registry.redhat.io` is unavailable or
      `quay.io/kubevirt/libguestfs-tools:v1.3.1` lacks an appliance, document and
      keep `hack/Containerfile.guestfs` (CentOS Stream 9, omitting `coreutils` due to
      `coreutils-single`, `libguestfs-make-fixed-appliance`, `chmod -R a+rX`).
  18. Warn clearly on minimal upload pods (`ubi9/ubi-minimal` lacks `tar`): stream
      qcow2 via `oc exec -i ... -- sh -c 'cat > /disks/disk.img'` instead of `oc cp`.

Deliverables & Verification:
- Implement all packages and unit/fake-cluster tests (`fixes_test.go` with `bash -n`
  checks on every generated script, `kube_test.go`, `plan_test.go`, `runner_test.go`).
- Run `go vet ./...`, `go test -v ./...`, `make build`, and confirm zero errors.
- Report `file bin/oc-vmfix` (must be statically linked, stripped) and verify
  `./bin/oc-vmfix --help`, `version`, and `template csv`.
- Do NOT overwrite files outside this workspace or push to any remote/cluster
  without asking.
```

---

## Step 3: Post-Build Verification Checklist (On Your Target Environment)
1. **Local checks:**
   - `go vet ./...` exits `0`
   - `go test -v ./...` passes all tests (including `bash -n`, active-Job refusal, annotation-clobber guard, `PlanHash`, `pw_version`, `--retry-failed`, RHEL 7/8/9 inspection/sync)
   - `file bin/oc-vmfix` reports `statically linked, stripped` (Linux) or `PE32+` (Windows `.exe`)
2. **Cluster checks (OKD/CRC or OpenShift Virtualization):**
   - If `registry.redhat.io` isn't authorized, build and push `hack/Containerfile.guestfs` to the internal registry.
   - Check `oc plugin list | grep vmfix` (watch for overshadow warnings if an old copy exists in `~/.local/bin` vs `/usr/local/bin`).
   - Run 1 non-prod `Block` PVC VM + 1 `Filesystem` PVC VM canary across RHEL 7 (BIOS & UEFI), 8, and 9.
   - Verify rerun idempotency (`status=unchanged`), `pw_version` rotation, `--retry-failed`, and 1 `VolumeSnapshot` restore drill before any production wave.
