package runner

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/sdarbha/vmops/internal/fixes"
	"github.com/sdarbha/vmops/internal/kube"
	"github.com/sdarbha/vmops/internal/plan"
)

// Options configures runtime execution of Inspect/Apply/Bulk runs.
type Options struct {
	DryRun         bool
	KeepJobs       bool
	Force          bool
	StreamLogs     bool
	StreamWriter   io.Writer
	GuestfsImage   string
	UseKVM         *bool
	ServiceAccount string
	Privileged     bool
	Password       string // plaintext supplied via prompt or --password-file (never logged)
	PasswordSecret string // existing Secret name containing key "rootpw"
	LogOut         io.Writer
	ReportWriter   *plan.ReportWriter
}

// Runner executes remediation workflows against OpenShift Virtualization.
type Runner struct {
	Client *kube.Client
	Opts   Options
	logMu  sync.Mutex
}

func (r *Runner) logf(format string, args ...any) {
	if r.Opts.LogOut != nil {
		r.logMu.Lock()
		defer r.logMu.Unlock()
		fmt.Fprintf(r.Opts.LogOut, format+"\n", args...)
	}
}

func (r *Runner) resolveGuestfsImage(p *plan.RemediationPlan) string {
	if r.Opts.GuestfsImage != "" {
		return r.Opts.GuestfsImage
	}
	if p != nil && p.Options.GuestfsImage != "" {
		return p.Options.GuestfsImage
	}
	return kube.DefaultGuestfsImage
}

func (r *Runner) resolveUseKVM(p *plan.RemediationPlan) bool {
	if r.Opts.UseKVM != nil {
		return *r.Opts.UseKVM
	}
	return p.Options.UseKVM
}

// InspectVM stops the VM if running, executes a read-only guestfs inspect Job, and returns parsed metadata.
func (r *Runner) InspectVM(ctx context.Context, namespace, vmName string, restartAfter bool, jobTimeout time.Duration) (*kube.VMInfo, *plan.InspectionResult, error) {
	info, err := r.Client.GetVMInfo(ctx, namespace, vmName)
	if err != nil {
		return nil, nil, err
	}
	running, err := r.Client.IsVMIRunning(ctx, namespace, vmName)
	if err != nil {
		return nil, nil, err
	}
	if running {
		r.logf("[%s/%s] Stopping VM for read-only disk inspection...", namespace, vmName)
		if err := r.Client.StopVM(ctx, info, 5*time.Minute); err != nil {
			return nil, nil, err
		}
		if restartAfter {
			defer func() {
				r.logf("[%s/%s] Restarting VM after inspection...", namespace, vmName)
				_ = r.Client.StartVM(context.Background(), info)
			}()
		}
	}

	suffix := fmt.Sprintf("%d", time.Now().Unix()%100000)
	jobName := kube.SanitizeName("vmfix-insp", vmName, suffix)
	diskPath := kube.DiskPathForMode(info.VolumeMode)
	script := fixes.BuildInspectScript(diskPath)

	useKVM := true
	if r.Opts.UseKVM != nil {
		useKVM = *r.Opts.UseKVM
	}
	job := kube.BuildGuestfsJob(kube.JobSpec{
		Name:               jobName,
		Namespace:          namespace,
		PVCName:            info.BootPVC,
		VolumeMode:         info.VolumeMode,
		Image:              r.resolveGuestfsImage(nil),
		Script:             script,
		UseKVM:             useKVM,
		ServiceAccountName: r.Opts.ServiceAccount,
		Privileged:         r.Opts.Privileged,
	})

	r.logf("[%s/%s] Running inspect Job %s on PVC %s (%s)...", namespace, vmName, jobName, info.BootPVC, info.VolumeMode)
	if !r.Opts.KeepJobs {
		defer func() { _ = r.Client.DeleteJob(context.Background(), namespace, jobName) }()
	}
	var streamOut io.Writer
	if r.Opts.StreamLogs {
		if r.Opts.StreamWriter != nil {
			streamOut = r.Opts.StreamWriter
		} else {
			streamOut = r.Opts.LogOut
		}
	}
	logs, err := r.Client.RunJobAndCollectLogs(ctx, job, jobTimeout, streamOut)
	if err != nil {
		return info, nil, err
	}
	res, err := fixes.ParseInspectLogs(logs)
	if err != nil {
		return info, nil, err
	}
	return info, res, nil
}

// ApplyPlan executes one RemediationPlan end-to-end with idempotency annotations and returns a BulkReportRow.
func (r *Runner) ApplyPlan(ctx context.Context, p *plan.RemediationPlan) plan.BulkReportRow {
	start := time.Now()
	planHash := p.PlanHash()
	row := plan.BulkReportRow{
		Namespace:      p.Metadata.Namespace,
		VMName:         p.Metadata.VMName,
		PlanHash:       planHash,
		ChangesApplied: strings.Join(p.EnabledFixNames(), ";"),
		Snapshot:       "no",
		AgentConnected: "n/a",
	}

	annotateOnFailure := false
	finish := func(status string, err error) plan.BulkReportRow {
		row.Status = status
		row.DurationSec = time.Since(start).Seconds()
		if err != nil {
			row.Error = err.Error()
		}
		if annotateOnFailure && (status == "failed" || status == "partial") {
			_ = r.Client.SetVMAnnotations(context.Background(), p.Metadata.Namespace, p.Metadata.VMName, map[string]string{
				kube.AnnotationPlanHash:    planHash,
				kube.AnnotationStatus:      status,
				kube.AnnotationLastApplied: time.Now().UTC().Format(time.RFC3339),
			})
		}
		return row
	}

	if err := p.Validate(); err != nil {
		return finish("failed", err)
	}
	if !p.HasChanges() {
		return finish("skipped", nil)
	}

	info, err := r.Client.GetVMInfo(ctx, p.Metadata.Namespace, p.Metadata.VMName)
	if err != nil {
		return finish("failed", err)
	}
	row.PVC = info.BootPVC
	row.VolumeMode = string(info.VolumeMode)

	// Idempotency check: skip VMs already remediated with the exact same plan hash unless --force.
	if !r.Opts.Force && !r.Opts.DryRun {
		if info.Annotations[kube.AnnotationPlanHash] == planHash && info.Annotations[kube.AnnotationStatus] == "succeeded" {
			r.logf("[%s/%s] Unchanged (plan hash %s already applied); skipping. Use --force to re-apply.", p.Metadata.Namespace, p.Metadata.VMName, planHash)
			row.Status = "unchanged"
			row.DurationSec = time.Since(start).Seconds()
			return row
		}
	}

	// Copy plan before applying runtime optimizations (e.g., skipping QGA if already connected).
	effective := *p
	if effective.Fixes.GuestAgent.Enabled && !r.Opts.Force {
		if connected, err := r.Client.IsAgentConnected(ctx, p.Metadata.Namespace, p.Metadata.VMName); err == nil && connected {
			r.logf("[%s/%s] qemu-guest-agent already connected; skipping guest-agent install.", p.Metadata.Namespace, p.Metadata.VMName)
			effective.Fixes.GuestAgent.Enabled = false
			row.AgentConnected = "true"
			row.ChangesApplied = strings.Join(effective.EnabledFixNames(), ";")
		}
	}
	if !effective.HasChanges() {
		r.logf("[%s/%s] Nothing left to apply; marking unchanged.", p.Metadata.Namespace, p.Metadata.VMName)
		_ = r.Client.SetVMAnnotations(ctx, p.Metadata.Namespace, p.Metadata.VMName, map[string]string{
			kube.AnnotationPlanHash:    planHash,
			kube.AnnotationStatus:      "succeeded",
			kube.AnnotationLastApplied: time.Now().UTC().Format(time.RFC3339),
		})
		row.Status = "unchanged"
		row.DurationSec = time.Since(start).Seconds()
		return row
	}

	resolvedMAC := effective.Fixes.Network.MACAddress
	if resolvedMAC == "" {
		resolvedMAC = info.PrimaryMAC
	}

	script, err := fixes.BuildApplyScript(&effective, fixes.ApplyContext{
		DiskPath:    kube.DiskPathForMode(info.VolumeMode),
		ResolvedMAC: resolvedMAC,
	})
	if err != nil {
		return finish("failed", err)
	}

	if r.Opts.DryRun {
		r.logf("=== DRY RUN: %s/%s (hash=%s) ===\n%s", p.Metadata.Namespace, p.Metadata.VMName, planHash, effective.Summary(info.BootPVC, string(info.VolumeMode), resolvedMAC))
		r.logf("--- Generated Job Script ---\n%s", script)
		return finish("dry-run", nil)
	}

	// Ensure root password Secret is available when resetting root password.
	secretName := r.Opts.PasswordSecret
	var tempSecretName string
	if effective.Fixes.RootPassword.Enabled {
		if secretName == "" {
			if r.Opts.Password == "" {
				return finish("failed", fmt.Errorf("root password reset requested but no password or --password-secret provided"))
			}
			suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1000000)
			tempSecretName = kube.SanitizeName("vmfix-pw", p.Metadata.VMName, suffix)
			secret := kube.BuildPasswordSecret(tempSecretName, p.Metadata.Namespace, r.Opts.Password)
			if err := r.Client.CreateSecret(ctx, secret); err != nil {
				return finish("failed", fmt.Errorf("create temp password secret: %w", err))
			}
			secretName = tempSecretName
			defer func() {
				_ = r.Client.DeleteSecret(context.Background(), p.Metadata.Namespace, tempSecretName)
			}()
		}
	}

	if !effective.Options.SelinuxRelabel && ((effective.Fixes.GuestAgent.Enabled && effective.Fixes.GuestAgent.Mode == plan.QGAModeFirstBoot) || (effective.Fixes.Network.Enabled && effective.Fixes.Network.ActivateOnBoot)) {
		r.logf("[%s/%s] WARNING: selinuxRelabel=false with firstboot service may cause AVC denials under SELinux Enforcing.", p.Metadata.Namespace, p.Metadata.VMName)
	}

	// Refuse to clobber an active Job for the same VM; clean up completed/failed leftovers.
	if err := r.Client.DeleteJobsByVM(ctx, p.Metadata.Namespace, p.Metadata.VMName); err != nil {
		return finish("failed", err)
	}

	// From this point on, mutation begins — record failure/partial status in VM annotations.
	annotateOnFailure = true

	// Stop VM if currently running so PVC is unlocked.
	running, err := r.Client.IsVMIRunning(ctx, p.Metadata.Namespace, p.Metadata.VMName)
	if err != nil {
		return finish("failed", err)
	}
	if running {
		r.logf("[%s/%s] Stopping VM...", p.Metadata.Namespace, p.Metadata.VMName)
		if err := r.Client.StopVM(ctx, info, 5*time.Minute); err != nil {
			return finish("failed", err)
		}
	}

	// Optional VolumeSnapshot before mutating the PVC (reuses existing snapshot for the same plan hash).
	if effective.Options.SnapshotBefore {
		existingSnap, _ := r.Client.FindVolumeSnapshotByPlanHash(ctx, p.Metadata.Namespace, info.BootPVC, planHash)
		if existingSnap != "" && !r.Opts.Force {
			r.logf("[%s/%s] Reusing existing VolumeSnapshot %s for plan hash %s.", p.Metadata.Namespace, p.Metadata.VMName, existingSnap, planHash)
			row.Snapshot = existingSnap
		} else {
			snapName := kube.SanitizeName("vmfix-snap", p.Metadata.VMName, fmt.Sprintf("%d", time.Now().Unix()%100000))
			r.logf("[%s/%s] Creating VolumeSnapshot %s...", p.Metadata.Namespace, p.Metadata.VMName, snapName)
			if err := r.Client.CreateVolumeSnapshot(ctx, p.Metadata.Namespace, info.BootPVC, snapName, planHash, 5*time.Minute); err != nil {
				return finish("failed", err)
			}
			row.Snapshot = snapName
		}
	}

	// Build and run apply Job.
	jobName := kube.SanitizeName("vmfix", p.Metadata.VMName, fmt.Sprintf("%d", time.Now().UnixNano()%1000000))
	rpmPVC := ""
	if effective.Fixes.GuestAgent.Enabled && effective.Fixes.GuestAgent.Mode == plan.QGAModeOfflineRPM {
		rpmPVC = effective.Fixes.GuestAgent.RPMPVC
	}
	job := kube.BuildGuestfsJob(kube.JobSpec{
		Name:               jobName,
		Namespace:          p.Metadata.Namespace,
		PVCName:            info.BootPVC,
		VolumeMode:         info.VolumeMode,
		Image:              r.resolveGuestfsImage(&effective),
		Script:             script,
		UseKVM:             r.resolveUseKVM(&effective),
		SecretName:         secretName,
		RPMPVCName:         rpmPVC,
		VMNameLabel:        p.Metadata.VMName,
		PlanHashLabel:      planHash,
		ServiceAccountName: r.Opts.ServiceAccount,
		Privileged:         r.Opts.Privileged,
	})

	r.logf("[%s/%s] Running remediation Job %s...", p.Metadata.Namespace, p.Metadata.VMName, jobName)
	if !r.Opts.KeepJobs {
		defer func() { _ = r.Client.DeleteJob(context.Background(), p.Metadata.Namespace, jobName) }()
	}
	var streamOut io.Writer
	if r.Opts.StreamLogs {
		if r.Opts.StreamWriter != nil {
			streamOut = r.Opts.StreamWriter
		} else {
			streamOut = r.Opts.LogOut
		}
	}
	jobTimeout := time.Duration(effective.Options.JobTimeoutSeconds) * time.Second
	if _, err := r.Client.RunJobAndCollectLogs(ctx, job, jobTimeout, streamOut); err != nil {
		return finish("failed", err)
	}

	// Start VM again if requested.
	if effective.Options.RestartVM {
		r.logf("[%s/%s] Starting VM...", p.Metadata.Namespace, p.Metadata.VMName)
		if err := r.Client.StartVM(ctx, info); err != nil {
			return finish("failed", err)
		}
		if effective.Options.WaitForAgent {
			r.logf("[%s/%s] Waiting for qemu-guest-agent (AgentConnected)...", p.Metadata.Namespace, p.Metadata.VMName)
			if err := r.Client.WaitForGuestAgent(ctx, p.Metadata.Namespace, p.Metadata.VMName, time.Duration(effective.Options.AgentTimeoutSeconds)*time.Second); err != nil {
				row.AgentConnected = "timeout"
				return finish("partial", err)
			}
			row.AgentConnected = "true"
		}
	}

	// Persist idempotency annotations on success.
	if err := r.Client.SetVMAnnotations(ctx, p.Metadata.Namespace, p.Metadata.VMName, map[string]string{
		kube.AnnotationPlanHash:    planHash,
		kube.AnnotationStatus:      "succeeded",
		kube.AnnotationLastApplied: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		r.logf("[%s/%s] WARNING: remediation succeeded but failed to record VM annotations: %v", p.Metadata.Namespace, p.Metadata.VMName, err)
	}

	r.logf("[%s/%s] Done in %.1fs.", p.Metadata.Namespace, p.Metadata.VMName, time.Since(start).Seconds())
	row.Status = "success"
	row.DurationSec = time.Since(start).Seconds()
	return row
}

// RunBulk executes a slice of plans with bounded concurrency, flushes rows incrementally
// to Opts.ReportWriter when provided, and preserves input order in the returned report.
func (r *Runner) RunBulk(ctx context.Context, plans []*plan.RemediationPlan, concurrency int) []plan.BulkReportRow {
	if concurrency <= 0 {
		concurrency = 1
	}
	if concurrency > len(plans) {
		concurrency = len(plans)
	}

	results := make([]plan.BulkReportRow, len(plans))
	jobs := make(chan int, len(plans))
	for i := range plans {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				var row plan.BulkReportRow
				if ctx.Err() != nil {
					p := plans[idx]
					row = plan.BulkReportRow{
						Namespace: p.Metadata.Namespace,
						VMName:    p.Metadata.VMName,
						PlanHash:  p.PlanHash(),
						Status:    "cancelled",
						Error:     ctx.Err().Error(),
					}
				} else {
					row = r.ApplyPlan(ctx, plans[idx])
				}
				results[idx] = row
				if r.Opts.ReportWriter != nil {
					_ = r.Opts.ReportWriter.WriteRow(row)
				}
			}
		}()
	}
	wg.Wait()
	return results
}
