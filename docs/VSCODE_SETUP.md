# VS Code Setup Guide (with Fable or Gemini Helium)

This guide gets a new contributor up and running in **VS Code** for **spec-based development** on `oc-vmfix` using **Fable** or **Gemini Helium**.

---

## 1. Prerequisites
- **VS Code** installed
- **Go 1.24+** installed and on `$PATH` (`go version`)
- **`oc` CLI** installed (`oc version --client`) — only required for live cluster tests
- Access to the repository folder: `/home/sdarbha/Projects/vmops`

---

## 2. Open the Workspace & Install Recommended Extensions

```bash
code /home/sdarbha/Projects/vmops
```

VS Code reads [.vscode/extensions.json](../.vscode/extensions.json) and prompts you to install recommended extensions:
- **Go** (`golang.go`) — IntelliSense, `go test`, `go vet`, debugging (`dlv`)
- **YAML** (`redhat.vscode-yaml`) — schema highlighting for `examples/plan.yaml` & `deploy/rbac.yaml`
- **Markdown All in One** (`yzhang.markdown-all-in-one`) — spec & doc editing
- **Mermaid Preview** (`bierner.markdown-mermaid`) — renders diagrams in `SPEC.md`

Pre-configured workspace files already included:
- [.vscode/settings.json](../.vscode/settings.json) — Go formatting on save, test flags, `go vet`
- [.vscode/tasks.json](../.vscode/tasks.json) — one-click **Build**, **Test**, **Vet**, and **Install** tasks (`Ctrl+Shift+B` runs Build)
- [.vscode/launch.json](../.vscode/launch.json) — ready-to-run debug profiles (`--help`, `template csv`, single-VM `--dry-run`, bulk `--dry-run`)

---

## 3. Spec-Based Development Workflow (Fable / Gemini Helium)

This repo follows a strict **Intent → Spec → Sub-Spec → Code → Test** loop so AI coding assistants stay grounded in documented contracts and never drift from requirements.

### Context Loading Order
Whenever starting a new task or chat session in **Fable** or **Gemini Helium**, point it at only the relevant documents:

1. **Always include:**
   - [INTENT.md](../INTENT.md) (goals, non-goals, constraints, security rules)
   - [SPEC.md](../SPEC.md) (architecture, CLI contract, annotations, high-level pseudocode)
2. **Include the matching sub-spec:**
   - Plan / CSV / hashing changes → [specs/remediation-plan.spec.md](../specs/remediation-plan.spec.md)
   - Guestfs / RHEL 7-8-9 / fstab / kernel / QGA changes → [specs/guestfs-fixes.spec.md](../specs/guestfs-fixes.spec.md)
   - Bulk runner / annotations / snapshots / retry → [specs/bulk-idempotency.spec.md](../specs/bulk-idempotency.spec.md)
   - TUI menus / live log streaming → [specs/tui-live-logs.spec.md](../specs/tui-live-logs.spec.md)
3. **Include the target source & test files** referenced at the top of that sub-spec.

### The 5-Step Spec-Driven Loop
1. **Update the spec first** (before changing Go code): edit the acceptance criteria / schema / pseudocode in the relevant `specs/*.spec.md` (and `INTENT.md` if a goal or non-goal changed).
2. **Ask Fable or Gemini Helium to propose the minimal diff** matching that spec.
3. **Implement code + unit tests together** (every generated bash script change must keep `assertBashSyntax` / `bash -n` passing).
4. **Verify via VS Code Tasks** (or terminal):
   ```bash
   go vet ./... && go test -v ./... && make build
   ```
5. **Confirm zero spec drift:** review the diff to ensure `SPEC.md`, `README.md`, and `deploy/rbac.yaml` match any new flags, annotations, or Kubernetes verbs.

---

## 4. Ready-to-Paste Starter Prompts

### Feature / Change Prompt (Fable or Gemini Helium)
```text
Read INTENT.md, SPEC.md, and specs/<relevant-spec>.spec.md.
Task: <describe the change or bug fix>.

Follow spec-based development:
1. Propose the exact spec update in specs/<relevant-spec>.spec.md first (if contract/behavior changes).
2. Implement the minimal Go change matching the spec and existing package boundaries.
3. Add or update unit tests (keep `bash -n` checks for script builders and fake-client tests for runner changes).
4. Run `go vet ./...`, `go test -v ./...`, and `make build`, then summarize any spec/RBAC/doc updates.
```

### Example: Adding Ubuntu `netplan` Support
```text
Read INTENT.md, SPEC.md, and specs/guestfs-fixes.spec.md.
Add read-only detection of /etc/netplan/*.yaml during inspect and safe MAC-matched
set-name updates during apply without breaking RHEL 7/8/9 behavior.
Update specs/guestfs-fixes.spec.md, internal/plan/plan.go, internal/fixes/inspect.go,
internal/fixes/apply.go, and internal/fixes/fixes_test.go.
```

### Example: Review / Audit Prompt
```text
Read INTENT.md, SPEC.md, and deploy/rbac.yaml.
Verify that every Kubernetes API call in internal/kube/client.go is covered by
deploy/rbac.yaml with least-privilege verbs, and that no plaintext password can
ever appear in CLI args, Job manifests, CSV reports, or logs.
```

---

## 5. Debugging & Running in VS Code
1. Open **Run and Debug** (`Ctrl+Shift+D`).
2. Choose one of the pre-configured profiles in [.vscode/launch.json](../.vscode/launch.json):
   - **`oc-vmfix: help`** — sanity-check the binary starts
   - **`oc-vmfix: bulk dry-run (examples/vms.csv)`** — edit `args` with your namespace/CSV
   - **`oc-vmfix: single vm dry-run`** — edit `<vm-name>` and `<namespace>` before running
3. Run tests inline using CodeLens (`run test` / `debug test`) above any `Test*` function in `*_test.go`.
4. To build/install from the command palette: `Terminal: Run Task` → `oc-vmfix: test`, `oc-vmfix: vet`, `oc-vmfix: build`, or `oc-vmfix: install`.

---

## 6. Cross-Platform & Offline Build Notes
- **Static Linux binary (RHEL 7/8/9/10 safe):** `make build` uses `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 -ldflags="-s -w"`, producing a stripped static executable with zero glibc dependency.
- **Windows 11 binary (`oc-vmfix.exe`):** `make build-windows` cross-compiles `bin/oc-vmfix.exe` (required `.exe` suffix for `oc` discovery on Windows).
- **Offline Go module note:** This project builds cleanly with minimal dependencies (`client-go`, `pflag`, `yaml.v3`, `golang.org/x/term`). If working in an air-gapped environment or offline sandbox with a populated `GOMODCACHE`, run:
```bash
GOPROXY=off go test ./...
GOPROXY=off make build
```
