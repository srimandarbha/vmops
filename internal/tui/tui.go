package tui

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/sdarbha/vmops/internal/kube"
	"github.com/sdarbha/vmops/internal/plan"
	"golang.org/x/term"
)

const (
	colorReset  = "\033[0m"
	colorBold   = "\033[1m"
	colorCyan   = "\033[36m"
	colorGreen  = "\033[32m"
	colorYellow = "\033[33m"
	colorRed    = "\033[31m"
	colorDim    = "\033[2m"
)

// RunInteractive builds a RemediationPlan interactively using live inspection data.
// Returns the plan, optional root password (if reset enabled), whether the user confirmed applying, and any error.
func RunInteractive(info *kube.VMInfo, insp *plan.InspectionResult) (*plan.RemediationPlan, string, bool, error) {
	p := plan.NewDefaultPlan(info.Namespace, info.Name)

	fmt.Printf("\n%s%s═══ oc-vmfix Interactive Remediation ═══%s\n", colorBold, colorCyan, colorReset)
	fmt.Printf("VM:       %s/%s\n", info.Namespace, info.Name)
	fmt.Printf("Boot PVC: %s (%s)\n", info.BootPVC, info.VolumeMode)
	if info.PrimaryMAC != "" {
		fmt.Printf("MAC:      %s\n", info.PrimaryMAC)
	}
	if insp != nil {
		if insp.OSPrettyName != "" {
			fmt.Printf("OS:       %s (major=%d, SELinux=%s)\n", insp.OSPrettyName, insp.OSMajorVersion, nonEmpty(insp.SELinuxMode, "unknown"))
		}
		if insp.DefaultKernel != "" {
			grubInfo := ""
			if insp.GRUBConfigPath != "" {
				grubInfo = fmt.Sprintf(", grub=%s", insp.GRUBConfigPath)
			}
			fmt.Printf("Kernel:   %s (BLS: %v, %d installed%s)\n", insp.DefaultKernel, insp.UsesBLS, len(insp.Kernels), grubInfo)
		}
		if insp.NetworkConfigStyle != "" {
			fmt.Printf("NetCfg:   %s (ifcfg=%d, nmconnection=%d)\n", insp.NetworkConfigStyle, len(insp.IfcfgFiles), len(insp.NMConnectionFiles))
		}
		if insp.HasPersistentNetRules {
			fmt.Printf("%sWarning:%s  /etc/udev/rules.d/70-persistent-net.rules exists (may conflict with .link rename)\n", colorYellow, colorReset)
		}
		fmt.Printf("QGA:      installed=%v, enabled=%v\n", insp.QGAInstalled, insp.QGAEnabled)
		if len(insp.LinkFiles) > 0 {
			fmt.Printf("Links:    %d file(s) in /etc/systemd/network/\n", len(insp.LinkFiles))
		}
	}
	fmt.Println()

	// 1. Choose remediation tasks.
	options := []string{
		"Reset root password",
		"Fix network interface rename (10-v2v-<iface>.link)",
		"Modify /etc/fstab entries",
		"Switch default boot kernel (rollback to older kernel)",
		"Install & enable qemu-guest-agent",
	}
	selected, err := MultiSelect("Select remediation actions (Up/Down, Space to toggle, Enter to continue):", options, []bool{true, true, false, false, true})
	if err != nil {
		return nil, "", false, err
	}

	var rootPW string

	// 2. Root password details.
	if selected[0] {
		p.Fixes.RootPassword.Enabled = true
		pw, err := ReadPassword("Enter new root password (input hidden): ")
		if err != nil {
			return nil, "", false, err
		}
		if pw == "" {
			return nil, "", false, fmt.Errorf("root password cannot be empty")
		}
		pw2, err := ReadPassword("Confirm new root password: ")
		if err != nil {
			return nil, "", false, err
		}
		if pw != pw2 {
			return nil, "", false, fmt.Errorf("passwords do not match")
		}
		rootPW = pw
		expire, err := Confirm("Force password change on first login (chage -d 0 root)?", false)
		if err != nil {
			return nil, "", false, err
		}
		p.Fixes.RootPassword.ExpireOnFirstLogin = expire
	}

	// 3. Network .link details.
	if selected[1] {
		p.Fixes.Network.Enabled = true
		iface, err := PromptText("Target interface name", "ens192")
		if err != nil {
			return nil, "", false, err
		}
		macDefault := info.PrimaryMAC
		mac, err := PromptText("MAC address for [Match]", macDefault)
		if err != nil {
			return nil, "", false, err
		}
		syncProfiles, err := Confirm("Sync matching ifcfg / .nmconnection profiles and comment conflicting 70-persistent-net.rules?", true)
		if err != nil {
			return nil, "", false, err
		}
		activate, err := Confirm(fmt.Sprintf("Activate %q on first boot via nmcli?", iface), true)
		if err != nil {
			return nil, "", false, err
		}
		p.Fixes.Network.InterfaceName = iface
		p.Fixes.Network.MACAddress = mac
		p.Fixes.Network.SyncProfiles = syncProfiles
		p.Fixes.Network.ActivateOnBoot = activate
	}

	// 4. /etc/fstab editor.
	if selected[2] {
		if err := configureFstab(p, insp); err != nil {
			return nil, "", false, err
		}
	}

	// 5. Kernel rollback selector.
	if selected[3] {
		if err := configureKernel(p, insp); err != nil {
			return nil, "", false, err
		}
	}

	// 6. qemu-guest-agent options.
	if selected[4] {
		p.Fixes.GuestAgent.Enabled = true
		modeIdx, err := Select("Select qemu-guest-agent install mode:", []string{
			"firstboot  - Install on next boot via systemd (uses network + dnf/yum/apt)",
			"offline-rpm - Install offline from RPM PVC before boot (air-gapped)",
		}, 0)
		if err != nil {
			return nil, "", false, err
		}
		if modeIdx == 0 {
			p.Fixes.GuestAgent.Mode = plan.QGAModeFirstBoot
		} else {
			p.Fixes.GuestAgent.Mode = plan.QGAModeOfflineRPM
			rpmPVC, err := PromptText("PVC name containing qemu-guest-agent RPMs", "")
			if err != nil {
				return nil, "", false, err
			}
			p.Fixes.GuestAgent.RPMPVC = rpmPVC
		}
		waitQGA, err := Confirm("Wait for AgentConnected=True after starting VM?", true)
		if err != nil {
			return nil, "", false, err
		}
		p.Options.WaitForAgent = waitQGA
	}

	// 7. Safety & runtime options.
	if p.HasChanges() {
		snap, err := Confirm("Create a VolumeSnapshot before modifying the disk?", true)
		if err != nil {
			return nil, "", false, err
		}
		p.Options.SnapshotBefore = snap

		relabel, err := Confirm("Run SELinux relabel after disk edits?", true)
		if err != nil {
			return nil, "", false, err
		}
		p.Options.SelinuxRelabel = relabel

		restart, err := Confirm("Start the VM automatically when finished?", true)
		if err != nil {
			return nil, "", false, err
		}
		p.Options.RestartVM = restart
	}

	if err := p.Validate(); err != nil {
		return nil, "", false, err
	}

	// 8. Final diff/plan preview.
	fmt.Printf("\n%s%s─── Planned Changes ───%s\n", colorBold, colorGreen, colorReset)
	fmt.Print(p.Summary(info.BootPVC, string(info.VolumeMode), info.PrimaryMAC))
	fmt.Println()

	if !p.HasChanges() {
		fmt.Println("No actions selected. Exiting.")
		return p, "", false, nil
	}

	confirmed, err := Confirm("Proceed with applying these changes?", false)
	if err != nil {
		return nil, "", false, err
	}
	return p, rootPW, confirmed, nil
}

func configureFstab(p *plan.RemediationPlan, insp *plan.InspectionResult) error {
	modeIdx, err := Select("How do you want to modify /etc/fstab?", []string{
		"Add 'nofail' to all non-root/non-swap mounts (safe v2v default)",
		"Edit specific /etc/fstab lines interactively",
		"Add a new /etc/fstab entry",
		"Skip /etc/fstab changes",
	}, 0)
	if err != nil {
		return err
	}

	switch modeIdx {
	case 0:
		p.Fixes.Fstab.Action = plan.FstabActionNofailNonRoot
		return nil
	case 1:
		if insp == nil || len(insp.FstabLines) == 0 {
			match, err := PromptText("Enter substring to match in /etc/fstab", "")
			if err != nil {
				return err
			}
			opIdx, err := Select("Action for matching line:", []string{"comment out", "add nofail", "replace line"}, 0)
			if err != nil {
				return err
			}
			edit := plan.FstabEdit{Match: match}
			switch opIdx {
			case 0:
				edit.Operation = plan.FstabOpComment
			case 1:
				edit.Operation = plan.FstabOpNofail
			case 2:
				edit.Operation = plan.FstabOpReplace
				nl, err := PromptText("Replacement line", "")
				if err != nil {
					return err
				}
				edit.NewLine = nl
			}
			p.Fixes.Fstab.Action = plan.FstabActionCustom
			p.Fixes.Fstab.Edits = append(p.Fixes.Fstab.Edits, edit)
			return nil
		}

		// Show actual lines from the inspected guest.
		var display []string
		var lineNums []int
		for i, line := range insp.FstabLines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			tag := ""
			if plan.IsCriticalMountLine(line) {
				tag = " [CRITICAL]"
			}
			display = append(display, fmt.Sprintf("L%d: %s%s", i+1, line, tag))
			lineNums = append(lineNums, i+1)
		}
		if len(display) == 0 {
			fmt.Println("No active entries found in /etc/fstab.")
			return nil
		}
		picks, err := MultiSelect("Select /etc/fstab lines to modify:", display, nil)
		if err != nil {
			return err
		}
		for i, chosen := range picks {
			if !chosen {
				continue
			}
			ln := lineNums[i]
			orig := insp.FstabLines[ln-1]
			fmt.Printf("\n%sSelected L%d:%s %s\n", colorBold, ln, colorReset, orig)
			opIdx, err := Select("Choose action:", []string{"comment out (#vmfix#)", "add nofail option", "replace entire line"}, 0)
			if err != nil {
				return err
			}
			edit := plan.FstabEdit{LineNumber: ln}
			switch opIdx {
			case 0:
				if plan.IsCriticalMountLine(orig) {
					ok, err := Confirm(fmt.Sprintf("%sWARNING: critical mount!%s Really comment out L%d?", colorRed, colorReset, ln), false)
					if err != nil {
						return err
					}
					if !ok {
						continue
					}
					p.Options.ForceCriticalFstab = true
				}
				edit.Operation = plan.FstabOpComment
			case 1:
				edit.Operation = plan.FstabOpNofail
			case 2:
				edit.Operation = plan.FstabOpReplace
				nl, err := PromptText("New line", orig)
				if err != nil {
					return err
				}
				edit.NewLine = nl
			}
			p.Fixes.Fstab.Edits = append(p.Fixes.Fstab.Edits, edit)
		}
		if len(p.Fixes.Fstab.Edits) > 0 {
			p.Fixes.Fstab.Action = plan.FstabActionCustom
		}
		return nil
	case 2:
		nl, err := PromptText("New /etc/fstab line (device mountpoint fstype opts dump pass)", "")
		if err != nil {
			return err
		}
		if strings.TrimSpace(nl) != "" {
			p.Fixes.Fstab.Action = plan.FstabActionCustom
			p.Fixes.Fstab.Edits = append(p.Fixes.Fstab.Edits, plan.FstabEdit{
				Operation: plan.FstabOpAdd,
				NewLine:   nl,
			})
		}
		return nil
	default:
		p.Fixes.Fstab.Action = plan.FstabActionNone
		return nil
	}
}

func configureKernel(p *plan.RemediationPlan, insp *plan.InspectionResult) error {
	p.Fixes.Kernel.Enabled = true
	if insp != nil && len(insp.Kernels) > 0 {
		items := make([]string, len(insp.Kernels))
		defIdx := 0
		for i, k := range insp.Kernels {
			tag := ""
			if k.Default {
				tag = " (current default)"
			}
			items[i] = fmt.Sprintf("[%d] %s%s", k.Index, k.Version, tag)
			if !k.Default && defIdx == 0 {
				defIdx = i
			}
		}
		idx, err := Select("Select kernel to set as default:", items, defIdx)
		if err != nil {
			return err
		}
		p.Fixes.Kernel.TargetKernel = insp.Kernels[idx].Version
	} else {
		kver, err := PromptText("Target kernel version (e.g. 5.14.0-362.8.1.el9_3.x86_64)", "")
		if err != nil {
			return err
		}
		p.Fixes.Kernel.TargetKernel = kver
	}

	rebuild, err := Confirm("Check/rebuild initramfs with virtio drivers if missing?", true)
	if err != nil {
		return err
	}
	p.Fixes.Kernel.RebuildInitramfs = rebuild
	return nil
}

// Select renders a single-choice arrow-key menu (falls back to numbered prompt if not a TTY).
func Select(title string, options []string, defaultIdx int) (int, error) {
	if len(options) == 0 {
		return -1, fmt.Errorf("no options available")
	}
	if defaultIdx < 0 || defaultIdx >= len(options) {
		defaultIdx = 0
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return selectFallback(title, options, defaultIdx)
	}

	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return selectFallback(title, options, defaultIdx)
	}
	defer func() { _ = term.Restore(fd, oldState) }()

	cursor := defaultIdx
	render := func(first bool) {
		if !first {
			fmt.Printf("\033[%dA", len(options)+1)
		}
		fmt.Printf("\r\033[K%s%s%s\r\n", colorBold, title, colorReset)
		for i, opt := range options {
			if i == cursor {
				fmt.Printf("\r\033[K %s❯ %s%s\r\n", colorCyan, opt, colorReset)
			} else {
				fmt.Printf("\r\033[K   %s%s%s\r\n", colorDim, opt, colorReset)
			}
		}
	}

	render(true)
	buf := make([]byte, 3)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil {
			return -1, err
		}
		if n == 1 {
			switch buf[0] {
			case 3: // Ctrl-C
				return -1, fmt.Errorf("cancelled")
			case 13, 10: // Enter
				return cursor, nil
			case 'j':
				if cursor < len(options)-1 {
					cursor++
				}
			case 'k':
				if cursor > 0 {
					cursor--
				}
			}
		} else if n == 3 && buf[0] == 27 && buf[1] == '[' {
			switch buf[2] {
			case 'A': // Up
				if cursor > 0 {
					cursor--
				}
			case 'B': // Down
				if cursor < len(options)-1 {
					cursor++
				}
			}
		}
		render(false)
	}
}

// MultiSelect renders a checkbox list (Space toggles, Enter confirms).
func MultiSelect(title string, options []string, defaults []bool) ([]bool, error) {
	checked := make([]bool, len(options))
	for i := range options {
		if i < len(defaults) {
			checked[i] = defaults[i]
		}
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return multiSelectFallback(title, options, checked)
	}

	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return multiSelectFallback(title, options, checked)
	}
	defer func() { _ = term.Restore(fd, oldState) }()

	cursor := 0
	render := func(first bool) {
		if !first {
			fmt.Printf("\033[%dA", len(options)+1)
		}
		fmt.Printf("\r\033[K%s%s%s\r\n", colorBold, title, colorReset)
		for i, opt := range options {
			box := "[ ]"
			if checked[i] {
				box = colorGreen + "[x]" + colorReset
			}
			prefix := "   "
			label := opt
			if i == cursor {
				prefix = colorCyan + " ❯ " + colorReset
				label = colorBold + opt + colorReset
			}
			fmt.Printf("\r\033[K%s%s %s\r\n", prefix, box, label)
		}
	}

	render(true)
	buf := make([]byte, 3)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil {
			return nil, err
		}
		if n == 1 {
			switch buf[0] {
			case 3: // Ctrl-C
				return nil, fmt.Errorf("cancelled")
			case 13, 10: // Enter
				return checked, nil
			case ' ':
				checked[cursor] = !checked[cursor]
			case 'j':
				if cursor < len(options)-1 {
					cursor++
				}
			case 'k':
				if cursor > 0 {
					cursor--
				}
			}
		} else if n == 3 && buf[0] == 27 && buf[1] == '[' {
			switch buf[2] {
			case 'A':
				if cursor > 0 {
					cursor--
				}
			case 'B':
				if cursor < len(options)-1 {
					cursor++
				}
			}
		}
		render(false)
	}
}

// PromptText asks for a single line of text with an optional default.
func PromptText(prompt, defaultVal string) (string, error) {
	if defaultVal != "" {
		fmt.Printf("%s [%s]: ", prompt, defaultVal)
	} else {
		fmt.Printf("%s: ", prompt)
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	val := strings.TrimSpace(line)
	if val == "" {
		return defaultVal, nil
	}
	return val, nil
}

// Confirm asks a yes/no question.
func Confirm(prompt string, defaultYes bool) (bool, error) {
	hint := "[y/N]"
	if defaultYes {
		hint = "[Y/n]"
	}
	fmt.Printf("%s %s: ", prompt, hint)
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return false, err
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "" {
		return defaultYes, nil
	}
	return ans == "y" || ans == "yes", nil
}

// ReadPassword prompts for a password without echoing characters.
func ReadPassword(prompt string) (string, error) {
	fmt.Print(prompt)
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Println()
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	fmt.Println()
	if err != nil && len(line) == 0 {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func selectFallback(title string, options []string, defaultIdx int) (int, error) {
	fmt.Println(title)
	for i, opt := range options {
		marker := ""
		if i == defaultIdx {
			marker = " (default)"
		}
		fmt.Printf("  %d) %s%s\n", i+1, opt, marker)
	}
	val, err := PromptText("Enter choice number", strconv.Itoa(defaultIdx+1))
	if err != nil {
		return -1, err
	}
	idx, err := strconv.Atoi(val)
	if err != nil || idx < 1 || idx > len(options) {
		return -1, fmt.Errorf("invalid selection %q", val)
	}
	return idx - 1, nil
}

func multiSelectFallback(title string, options []string, defaults []bool) ([]bool, error) {
	fmt.Println(title)
	var defNums []string
	for i, opt := range options {
		if defaults[i] {
			defNums = append(defNums, strconv.Itoa(i+1))
		}
		fmt.Printf("  %d) %s\n", i+1, opt)
	}
	val, err := PromptText("Enter comma-separated numbers (empty for none)", strings.Join(defNums, ","))
	if err != nil {
		return nil, err
	}
	out := make([]bool, len(options))
	if strings.TrimSpace(val) == "" {
		return out, nil
	}
	for _, part := range strings.Split(val, ",") {
		idx, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || idx < 1 || idx > len(options) {
			return nil, fmt.Errorf("invalid selection %q", part)
		}
		out[idx-1] = true
	}
	return out, nil
}

func nonEmpty(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// LiveLogWriter renders streamed Kubernetes Job logs in a clean prefixed panel.
type LiveLogWriter struct {
	header string
	out    *os.File
	buf    string
}

// NewLiveLogWriter creates a LiveLogWriter writing to stderr (or stdout) and prints a header banner.
func NewLiveLogWriter(title string, out *os.File) *LiveLogWriter {
	if out == nil {
		out = os.Stderr
	}
	w := &LiveLogWriter{header: title, out: out}
	fmt.Fprintf(out, "\n%s%s┌─ Live Logs: %s ─────────────────────────────%s\n", colorBold, colorCyan, title, colorReset)
	return w
}

// Write implements io.Writer, emitting complete lines with colored phase/error tags.
func (w *LiveLogWriter) Write(p []byte) (int, error) {
	w.buf += string(p)
	for {
		idx := strings.IndexByte(w.buf, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(w.buf[:idx], "\r")
		w.buf = w.buf[idx+1:]
		w.emitLine(line)
	}
	return len(p), nil
}

// Close flushes any trailing partial line and prints a footer border.
func (w *LiveLogWriter) Close(ok bool) {
	if w.buf != "" {
		w.emitLine(strings.TrimRight(w.buf, "\r"))
		w.buf = ""
	}
	if ok {
		fmt.Fprintf(w.out, "%s%s└─ Stream finished (OK) ──────────────────────────────────%s\n\n", colorBold, colorGreen, colorReset)
	} else {
		fmt.Fprintf(w.out, "%s%s└─ Stream finished (ERROR) ───────────────────────────────%s\n\n", colorBold, colorRed, colorReset)
	}
}

func (w *LiveLogWriter) emitLine(line string) {
	tagColor := colorDim
	upper := strings.ToUpper(line)
	if strings.Contains(upper, "ERROR") || strings.Contains(upper, "FATAL") || strings.Contains(upper, "FAILED") {
		tagColor = colorRed
	} else if strings.Contains(upper, "WARN") {
		tagColor = colorYellow
	} else if strings.Contains(line, "[vmfix]") {
		tagColor = colorGreen
	}
	fmt.Fprintf(w.out, "%s│%s %s%s%s\n", colorCyan, colorReset, tagColor, line, colorReset)
}
