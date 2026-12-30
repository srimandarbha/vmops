package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/sdarbha/vmops/internal/kube"
	"github.com/sdarbha/vmops/internal/plan"
	"github.com/sdarbha/vmops/internal/runner"
	"github.com/sdarbha/vmops/internal/tui"
	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"
)

var version = "0.1.0"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage()
		return nil
	}

	switch args[0] {
	case "version":
		fmt.Printf("oc-vmfix %s\n", version)
		return nil
	case "template":
		return cmdTemplate(args[1:])
	case "inspect":
		return cmdInspect(ctx, args[1:])
	case "apply":
		return cmdApply(ctx, args[1:])
	case "bulk":
		return cmdBulk(ctx, args[1:])
	default:
		return cmdFix(ctx, args)
	}
}

func printUsage() {
	fmt.Print(`oc-vmfix - OpenShift Virtualization post-migration VM remediation plugin

Usage:
  oc vmfix <vm-name> [flags]           Inspect VM and launch interactive TUI (or apply directly with flags)
  oc vmfix inspect <vm-name> [flags]   Read-only inspection of guest fstab, kernels, NICs, and QGA
  oc vmfix apply -f <plan.yaml>        Apply a single YAML/JSON remediation plan
  oc vmfix bulk -f <vms.csv>           Remediate many VMs in parallel from a CSV file
  oc vmfix template [csv|yaml]         Print a starter CSV or YAML plan template
  oc vmfix version                     Show version

Examples:
  oc vmfix web-01 -n app-prod
  oc vmfix web-01 -n app-prod --reset-root-password --interface ens192 --install-qga --snapshot-before --stream-logs
  oc vmfix inspect web-01 -n app-prod -o yaml > web-01.plan.yaml
  oc vmfix apply -f web-01.plan.yaml --dry-run
  oc vmfix bulk -f vms.csv --concurrency 4 --report results.csv
  oc vmfix bulk -f vms.csv --retry-failed results.csv
  oc vmfix bulk -f vms.csv --force
`)
}

type commonFlags struct {
	namespace      string
	kubeconfig     string
	guestfsImage   string
	serviceAccount string
	privileged     bool
	dryRun         bool
	keepJobs       bool
	noKVM          bool
	force          bool
	streamLogs     bool
	passwordSecret string
	passwordFile   string
}

func addCommonFlags(fs *pflag.FlagSet, cf *commonFlags) {
	fs.StringVarP(&cf.namespace, "namespace", "n", "", "Target OpenShift namespace (defaults to current context)")
	fs.StringVar(&cf.kubeconfig, "kubeconfig", "", "Path to kubeconfig file")
	fs.StringVar(&cf.guestfsImage, "guestfs-image", "", "Override libguestfs-tools container image")
	fs.StringVar(&cf.serviceAccount, "service-account", "", "ServiceAccount name for guestfs Job pods")
	fs.BoolVar(&cf.privileged, "privileged", false, "Run guestfs Job container privileged (if required by cluster SCC)")
	fs.BoolVar(&cf.dryRun, "dry-run", false, "Print planned changes and generated script without modifying VMs")
	fs.BoolVar(&cf.keepJobs, "keep-jobs", false, "Do not delete temporary guestfs Jobs after completion")
	fs.BoolVar(&cf.noKVM, "no-kvm", false, "Disable devices.kubevirt.io/kvm request in guestfs Jobs")
	fs.BoolVar(&cf.force, "force", false, "Re-apply even if the VM annotation plan-hash already succeeded")
	fs.BoolVar(&cf.streamLogs, "stream-logs", false, "Stream live guestfs Job logs while running")
	fs.StringVar(&cf.passwordSecret, "password-secret", "", "Existing Secret name containing key 'rootpw'")
	fs.StringVar(&cf.passwordFile, "password-file", "", "Read root password from a local file")
}

func (cf *commonFlags) runnerOptions() (runner.Options, error) {
	opts := runner.Options{
		DryRun:         cf.dryRun,
		KeepJobs:       cf.keepJobs,
		Force:          cf.force,
		StreamLogs:     cf.streamLogs,
		GuestfsImage:   cf.guestfsImage,
		ServiceAccount: cf.serviceAccount,
		Privileged:     cf.privileged,
		PasswordSecret: cf.passwordSecret,
		LogOut:         os.Stderr,
	}
	if cf.noKVM {
		f := false
		opts.UseKVM = &f
	}
	if cf.passwordFile != "" {
		b, err := os.ReadFile(cf.passwordFile)
		if err != nil {
			return opts, fmt.Errorf("read --password-file: %w", err)
		}
		opts.Password = strings.TrimRight(string(b), "\r\n")
	}
	return opts, nil
}

func cmdTemplate(args []string) error {
	kind := "csv"
	if len(args) > 0 {
		kind = strings.ToLower(args[0])
	}
	switch kind {
	case "csv":
		fmt.Print(`namespace,vm_name,interface_name,mac_override,reset_root_pw,expire_root_pw,pw_version,install_qga,qga_mode,qga_rpm_pvc,kernel,rebuild_initramfs,fstab_action,snapshot,selinux_relabel
app-prod,web-01,ens192,,true,true,v1,true,firstboot,,,false,nofail-nonroot,true,true
db-prod,pg-01,ens224,52:54:00:ab:cd:ef,true,false,v1,true,firstboot,,5.14.0-362.8.1.el9_3.x86_64,true,none,true,true
`)
		return nil
	case "yaml", "plan":
		p := plan.NewDefaultPlan("app-prod", "web-01")
		p.Options.SnapshotBefore = true
		p.Options.WaitForAgent = true
		p.Fixes.RootPassword.Enabled = true
		p.Fixes.RootPassword.ExpireOnFirstLogin = true
		p.Fixes.Network.Enabled = true
		p.Fixes.Network.InterfaceName = "ens192"
		p.Fixes.GuestAgent.Enabled = true
		p.Fixes.GuestAgent.Mode = plan.QGAModeFirstBoot
		data, err := yaml.Marshal(p)
		if err != nil {
			return err
		}
		fmt.Print(string(data))
		return nil
	default:
		return fmt.Errorf("unknown template type %q (expected csv or yaml)", kind)
	}
}

func cmdInspect(ctx context.Context, args []string) error {
	fs := pflag.NewFlagSet("inspect", pflag.ContinueOnError)
	var cf commonFlags
	addCommonFlags(fs, &cf)
	output := fs.StringP("output", "o", "text", "Output format: text, json, or yaml (plan template)")
	restartAfter := fs.Bool("restart", true, "Restart VM after read-only inspection if it was running")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: oc vmfix inspect <vm-name> [flags]")
	}
	vmName := fs.Arg(0)

	client, err := kube.NewClient(cf.kubeconfig, cf.namespace)
	if err != nil {
		return err
	}
	ns := cf.namespace
	if ns == "" {
		ns = client.DefaultNamespace
	}
	ropts, err := cf.runnerOptions()
	if err != nil {
		return err
	}
	r := &runner.Runner{Client: client, Opts: ropts}
	info, insp, err := r.InspectVM(ctx, ns, vmName, *restartAfter, 10*time.Minute)
	if err != nil {
		return err
	}

	switch strings.ToLower(*output) {
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(insp)
	case "yaml":
		p := plan.NewDefaultPlan(info.Namespace, info.Name)
		p.Fixes.Network.MACAddress = info.PrimaryMAC
		if insp.DefaultKernel != "" {
			p.Fixes.Kernel.TargetKernel = strings.TrimPrefix(insp.DefaultKernel, "/boot/vmlinuz-")
		}
		data, err := yaml.Marshal(p)
		if err != nil {
			return err
		}
		fmt.Print(string(data))
		return nil
	default:
		fmt.Printf("VM:       %s/%s\n", info.Namespace, info.Name)
		fmt.Printf("Boot PVC: %s (%s)\n", info.BootPVC, info.VolumeMode)
		fmt.Printf("MAC:      %s\n", info.PrimaryMAC)
		fmt.Printf("OS:       %s (versionId=%s, major=%d, SELinux=%s)\n", insp.OSPrettyName, insp.OSVersionID, insp.OSMajorVersion, insp.SELinuxMode)
		fmt.Printf("Network:  style=%s (ifcfg=%d, nmconnection=%d, 70-persistent-net.rules=%v)\n",
			insp.NetworkConfigStyle, len(insp.IfcfgFiles), len(insp.NMConnectionFiles), insp.HasPersistentNetRules)
		fmt.Printf("Default Kernel: %s (BLS: %v, grubConfig: %s)\n", insp.DefaultKernel, insp.UsesBLS, insp.GRUBConfigPath)
		fmt.Println("Installed Kernels:")
		for _, k := range insp.Kernels {
			mark := " "
			if k.Default {
				mark = "*"
			}
			fmt.Printf("  %s [%d] %s\n", mark, k.Index, k.Version)
		}
		fmt.Printf("qemu-guest-agent: installed=%v enabled=%v\n", insp.QGAInstalled, insp.QGAEnabled)
		fmt.Printf("/etc/fstab (%d lines):\n", len(insp.FstabLines))
		for i, line := range insp.FstabLines {
			fmt.Printf("  %3d: %s\n", i+1, line)
		}
		if len(insp.LinkFiles) > 0 {
			fmt.Println("systemd .link files:")
			for _, lf := range insp.LinkFiles {
				fmt.Printf("  - %s\n", lf.Path)
			}
		}
		return nil
	}
}

func cmdApply(ctx context.Context, args []string) error {
	fs := pflag.NewFlagSet("apply", pflag.ContinueOnError)
	var cf commonFlags
	addCommonFlags(fs, &cf)
	planFile := fs.StringP("file", "f", "", "Path to YAML/JSON RemediationPlan file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *planFile == "" {
		return fmt.Errorf("usage: oc vmfix apply -f <plan.yaml> [flags]")
	}

	p, err := plan.LoadPlan(*planFile)
	if err != nil {
		return err
	}
	client, err := kube.NewClient(cf.kubeconfig, cf.namespace)
	if err != nil {
		return err
	}
	if p.Metadata.Namespace == "" {
		if cf.namespace != "" {
			p.Metadata.Namespace = cf.namespace
		} else {
			p.Metadata.Namespace = client.DefaultNamespace
		}
	}

	ropts, err := cf.runnerOptions()
	if err != nil {
		return err
	}
	if p.Fixes.RootPassword.Enabled && ropts.PasswordSecret == "" && ropts.Password == "" && !cf.dryRun {
		pw, err := tui.ReadPassword("Enter root password for plan (input hidden): ")
		if err != nil {
			return err
		}
		ropts.Password = pw
	}

	var live *tui.LiveLogWriter
	if cf.streamLogs && !cf.dryRun {
		live = tui.NewLiveLogWriter(fmt.Sprintf("%s/%s", p.Metadata.Namespace, p.Metadata.VMName), os.Stderr)
		ropts.StreamWriter = live
	}
	r := &runner.Runner{Client: client, Opts: ropts}
	row := r.ApplyPlan(ctx, p)
	if live != nil {
		live.Close(row.Status == "success" || row.Status == "unchanged" || row.Status == "skipped")
	}
	if row.Status == "failed" {
		return fmt.Errorf("%s/%s failed: %s", row.Namespace, row.VMName, row.Error)
	}
	if row.Status == "partial" {
		return fmt.Errorf("%s/%s completed with warning: %s", row.Namespace, row.VMName, row.Error)
	}
	fmt.Printf("%s/%s: %s (%s)\n", row.Namespace, row.VMName, row.Status, row.ChangesApplied)
	return nil
}

func cmdBulk(ctx context.Context, args []string) error {
	fs := pflag.NewFlagSet("bulk", pflag.ContinueOnError)
	var cf commonFlags
	addCommonFlags(fs, &cf)
	csvFile := fs.StringP("file", "f", "", "Path to bulk CSV file")
	concurrency := fs.Int("concurrency", 4, "Maximum VMs to remediate in parallel")
	reportPath := fs.String("report", "", "Output path for CSV report (defaults to vmfix-report-<timestamp>.csv)")
	retryFailed := fs.String("retry-failed", "", "Only run VMs whose status was failed/partial/cancelled in a previous report CSV")
	failOnPartial := fs.Bool("fail-on-partial", false, "Return non-zero exit code when any VM ends with status=partial")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *csvFile == "" {
		return fmt.Errorf("usage: oc vmfix bulk -f <vms.csv> [flags]")
	}

	client, err := kube.NewClient(cf.kubeconfig, cf.namespace)
	if err != nil {
		return err
	}
	defaultNS := cf.namespace
	if defaultNS == "" {
		defaultNS = client.DefaultNamespace
	}

	plans, err := plan.LoadBulkCSV(*csvFile, defaultNS)
	if err != nil {
		return err
	}

	if *retryFailed != "" {
		retryKeys, err := plan.LoadFailedKeysFromReport(*retryFailed)
		if err != nil {
			return err
		}
		var filtered []*plan.RemediationPlan
		for _, p := range plans {
			if retryKeys[p.Metadata.Namespace+"/"+p.Metadata.VMName] {
				filtered = append(filtered, p)
			}
		}
		fmt.Fprintf(os.Stderr, "[vmfix] Filtered bulk batch via --retry-failed: %d of %d VM(s) selected\n", len(filtered), len(plans))
		plans = filtered
		if len(plans) == 0 {
			fmt.Println("No failed/partial/cancelled VMs found to retry.")
			return nil
		}
	}

	needPW := false
	for _, p := range plans {
		if p.Fixes.RootPassword.Enabled {
			needPW = true
			break
		}
	}

	ropts, err := cf.runnerOptions()
	if err != nil {
		return err
	}
	if needPW && ropts.PasswordSecret == "" && ropts.Password == "" && !cf.dryRun {
		pw, err := tui.ReadPassword("Enter shared root password for bulk batch (input hidden): ")
		if err != nil {
			return err
		}
		if pw == "" {
			return fmt.Errorf("root password cannot be empty")
		}
		ropts.Password = pw
	}

	outPath := *reportPath
	if outPath == "" {
		outPath = plan.DefaultReportPath()
	}
	rw, err := plan.NewReportWriter(outPath)
	if err != nil {
		return fmt.Errorf("open report %s: %w", outPath, err)
	}
	ropts.ReportWriter = rw

	fmt.Fprintf(os.Stderr, "[vmfix] Validated %d VM(s) from %s (concurrency=%d, force=%v, dryRun=%v)\n",
		len(plans), *csvFile, *concurrency, cf.force, cf.dryRun)

	r := &runner.Runner{Client: client, Opts: ropts}
	rows := r.RunBulk(ctx, plans, *concurrency)
	if err := rw.Close(); err != nil {
		return fmt.Errorf("close report %s: %w", outPath, err)
	}

	var okCount, unchangedCount, failCount, partialCount, skipCount int
	for _, row := range rows {
		switch row.Status {
		case "success", "dry-run":
			okCount++
		case "unchanged":
			unchangedCount++
		case "partial":
			partialCount++
		case "skipped":
			skipCount++
		default:
			failCount++
		}
	}
	fmt.Printf("Bulk summary: total=%d ok=%d unchanged=%d partial=%d skipped=%d failed=%d\nReport: %s\n",
		len(rows), okCount, unchangedCount, partialCount, skipCount, failCount, outPath)
	if failCount > 0 {
		return fmt.Errorf("%d VM(s) failed; inspect %s or re-run with --retry-failed %s", failCount, outPath, outPath)
	}
	if *failOnPartial && partialCount > 0 {
		return fmt.Errorf("%d VM(s) finished with partial status; inspect %s or re-run with --retry-failed %s", partialCount, outPath, outPath)
	}
	return nil
}

func cmdFix(ctx context.Context, args []string) error {
	fs := pflag.NewFlagSet("vmfix", pflag.ContinueOnError)
	var cf commonFlags
	addCommonFlags(fs, &cf)

	resetPW := fs.Bool("reset-root-password", false, "Reset guest root password")
	expirePW := fs.Bool("expire-root-password", false, "Force password change on first login")
	iface := fs.String("interface", "", "Create /etc/systemd/network/10-v2v-<iface>.link")
	mac := fs.String("mac", "", "Override MAC address for .link file")
	kernel := fs.String("kernel", "", "Set default boot kernel version")
	rebuildInitramfs := fs.Bool("rebuild-initramfs", true, "Rebuild initramfs with virtio drivers if missing")
	fstabAction := fs.String("fstab-action", "none", "fstab action: none or nofail-nonroot")
	installQGA := fs.Bool("install-qga", false, "Install and enable qemu-guest-agent")
	qgaMode := fs.String("qga-mode", plan.QGAModeFirstBoot, "QGA install mode: firstboot or offline-rpm")
	qgaRPMPVC := fs.String("qga-rpm-pvc", "", "PVC containing qemu-guest-agent RPMs (for offline-rpm mode)")
	snapshot := fs.Bool("snapshot-before", false, "Create VolumeSnapshot before modifying disk")
	noRelabel := fs.Bool("no-selinux-relabel", false, "Skip SELinux relabel")
	noRestart := fs.Bool("no-restart", false, "Do not start VM after remediation")
	waitAgent := fs.Bool("wait-for-agent", false, "Wait for AgentConnected=True after starting VM")
	skipInspect := fs.Bool("skip-inspect", false, "Skip read-only inspect phase in interactive TUI mode")
	savePlanPath := fs.String("save-plan", "", "Save generated RemediationPlan YAML to this path")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		printUsage()
		return fmt.Errorf("expected a single VM name")
	}
	vmName := fs.Arg(0)

	client, err := kube.NewClient(cf.kubeconfig, cf.namespace)
	if err != nil {
		return err
	}
	ns := cf.namespace
	if ns == "" {
		ns = client.DefaultNamespace
	}
	ropts, err := cf.runnerOptions()
	if err != nil {
		return err
	}
	r := &runner.Runner{Client: client, Opts: ropts}

	flagMode := *resetPW || *iface != "" || *kernel != "" || *fstabAction != "none" || *installQGA

	var p *plan.RemediationPlan
	if flagMode {
		p = plan.NewDefaultPlan(ns, vmName)
		p.Options.SnapshotBefore = *snapshot
		p.Options.SelinuxRelabel = !*noRelabel
		p.Options.RestartVM = !*noRestart
		p.Options.WaitForAgent = *waitAgent
		p.Fixes.RootPassword.Enabled = *resetPW
		p.Fixes.RootPassword.ExpireOnFirstLogin = *expirePW
		if *iface != "" {
			p.Fixes.Network.Enabled = true
			p.Fixes.Network.InterfaceName = *iface
			p.Fixes.Network.MACAddress = *mac
		}
		if *kernel != "" {
			p.Fixes.Kernel.Enabled = true
			p.Fixes.Kernel.TargetKernel = *kernel
			p.Fixes.Kernel.RebuildInitramfs = *rebuildInitramfs
		}
		p.Fixes.Fstab.Action = *fstabAction
		if *installQGA {
			p.Fixes.GuestAgent.Enabled = true
			p.Fixes.GuestAgent.Mode = *qgaMode
			p.Fixes.GuestAgent.RPMPVC = *qgaRPMPVC
		}
		if err := p.Validate(); err != nil {
			return err
		}
		if p.Fixes.RootPassword.Enabled && r.Opts.PasswordSecret == "" && r.Opts.Password == "" && !cf.dryRun {
			pw, err := tui.ReadPassword("Enter new root password (input hidden): ")
			if err != nil {
				return err
			}
			r.Opts.Password = pw
		}
	} else {
		// Interactive TUI mode.
		var info *kube.VMInfo
		var insp *plan.InspectionResult
		if *skipInspect || cf.dryRun {
			info, err = client.GetVMInfo(ctx, ns, vmName)
			if err != nil {
				return err
			}
		} else {
			liveInsp := tui.NewLiveLogWriter(fmt.Sprintf("inspect %s/%s", ns, vmName), os.Stderr)
			r.Opts.StreamLogs = true
			r.Opts.StreamWriter = liveInsp
			info, insp, err = r.InspectVM(ctx, ns, vmName, false, 10*time.Minute)
			liveInsp.Close(err == nil)
			r.Opts.StreamLogs = false
			r.Opts.StreamWriter = nil
			if err != nil {
				return err
			}
		}
		var pw string
		var confirmed bool
		p, pw, confirmed, err = tui.RunInteractive(info, insp)
		if err != nil {
			return err
		}
		if pw != "" {
			r.Opts.Password = pw
		}
		if *savePlanPath != "" {
			if err := plan.SavePlan(*savePlanPath, p); err != nil {
				return err
			}
			fmt.Printf("Saved plan to %s\n", *savePlanPath)
		}
		if !confirmed {
			return nil
		}
	}

	if *savePlanPath != "" && flagMode {
		if err := plan.SavePlan(*savePlanPath, p); err != nil {
			return err
		}
		fmt.Printf("Saved plan to %s\n", *savePlanPath)
	}

	// Stream live guestfs Job logs in interactive TUI mode (or whenever --stream-logs is passed).
	var live *tui.LiveLogWriter
	if (!flagMode || cf.streamLogs) && !cf.dryRun {
		live = tui.NewLiveLogWriter(fmt.Sprintf("%s/%s", p.Metadata.Namespace, p.Metadata.VMName), os.Stderr)
		r.Opts.StreamLogs = true
		r.Opts.StreamWriter = live
	}
	row := r.ApplyPlan(ctx, p)
	if live != nil {
		live.Close(row.Status == "success" || row.Status == "unchanged" || row.Status == "skipped")
	}
	if row.Status == "failed" {
		return fmt.Errorf("%s/%s failed: %s", row.Namespace, row.VMName, row.Error)
	}
	if row.Status == "partial" {
		return fmt.Errorf("%s/%s completed with warning: %s", row.Namespace, row.VMName, row.Error)
	}
	fmt.Printf("%s/%s: %s (%s)\n", row.Namespace, row.VMName, row.Status, row.ChangesApplied)
	return nil
}
