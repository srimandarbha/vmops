package plan

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BulkReportRow represents one VM's outcome in a bulk CSV run.
type BulkReportRow struct {
	Namespace      string
	VMName         string
	PVC            string
	VolumeMode     string
	Status         string
	PlanHash       string
	ChangesApplied string
	Snapshot       string
	AgentConnected string
	DurationSec    float64
	Error          string
}

// LoadBulkCSV parses and validates a bulk VM remediation CSV file.
// Supported columns (header names are case-insensitive; order is flexible):
//
//	namespace, vm_name (required)
//	interface_name, mac_override
//	reset_root_pw, expire_root_pw
//	install_qga, qga_mode, qga_rpm_pvc
//	kernel, rebuild_initramfs
//	fstab_action
//	snapshot, selinux_relabel, restart_vm, wait_for_agent, use_kvm, guestfs_image
func LoadBulkCSV(path string, defaultNamespace string) ([]*RemediationPlan, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return ParseBulkCSV(f, defaultNamespace)
}

// ParseBulkCSV parses bulk CSV content from an io.Reader.
func ParseBulkCSV(r io.Reader, defaultNamespace string) ([]*RemediationPlan, error) {
	cr := csv.NewReader(r)
	cr.TrimLeadingSpace = true
	cr.Comment = '#'
	cr.FieldsPerRecord = -1

	records, err := cr.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("read CSV: %w", err)
	}
	if len(records) < 2 {
		return nil, fmt.Errorf("CSV must contain a header row and at least one VM row")
	}

	colIndex := make(map[string]int, len(records[0]))
	for i, h := range records[0] {
		key := strings.ToLower(strings.TrimSpace(h))
		if key != "" {
			colIndex[key] = i
		}
	}

	if _, ok := colIndex["vm_name"]; !ok {
		return nil, fmt.Errorf("CSV is missing required column %q", "vm_name")
	}

	get := func(row []string, name string) string {
		idx, ok := colIndex[name]
		if !ok || idx >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[idx])
	}

	seen := make(map[string]int)
	var plans []*RemediationPlan
	for rowNum, row := range records[1:] {
		lineNo := rowNum + 2
		vmName := get(row, "vm_name")
		if vmName == "" {
			continue
		}
		ns := get(row, "namespace")
		if ns == "" {
			ns = defaultNamespace
		}
		if ns == "" {
			return nil, fmt.Errorf("CSV line %d (%s): namespace is empty and no default namespace provided", lineNo, vmName)
		}
		key := ns + "/" + vmName
		if prevLine, dup := seen[key]; dup {
			return nil, fmt.Errorf("CSV line %d: duplicate VM %s (already defined on line %d)", lineNo, key, prevLine)
		}
		seen[key] = lineNo

		p := NewDefaultPlan(ns, vmName)

		if v, err := parseOptionalBool(get(row, "reset_root_pw"), false); err != nil {
			return nil, fmt.Errorf("CSV line %d (%s) reset_root_pw: %w", lineNo, key, err)
		} else {
			p.Fixes.RootPassword.Enabled = v
		}
		if v, err := parseOptionalBool(get(row, "expire_root_pw"), false); err != nil {
			return nil, fmt.Errorf("CSV line %d (%s) expire_root_pw: %w", lineNo, key, err)
		} else {
			p.Fixes.RootPassword.ExpireOnFirstLogin = v
		}
		if pwv := get(row, "pw_version"); pwv != "" {
			p.Fixes.RootPassword.Version = pwv
		}

		if iface := get(row, "interface_name"); iface != "" {
			p.Fixes.Network.Enabled = true
			p.Fixes.Network.InterfaceName = iface
			p.Fixes.Network.MACAddress = get(row, "mac_override")
			if v, err := parseOptionalBool(get(row, "activate_on_boot"), true); err != nil {
				return nil, fmt.Errorf("CSV line %d (%s) activate_on_boot: %w", lineNo, key, err)
			} else {
				p.Fixes.Network.ActivateOnBoot = v
			}
		}

		if kver := get(row, "kernel"); kver != "" {
			p.Fixes.Kernel.Enabled = true
			p.Fixes.Kernel.TargetKernel = kver
			if v, err := parseOptionalBool(get(row, "rebuild_initramfs"), true); err != nil {
				return nil, fmt.Errorf("CSV line %d (%s) rebuild_initramfs: %w", lineNo, key, err)
			} else {
				p.Fixes.Kernel.RebuildInitramfs = v
			}
		}

		if action := get(row, "fstab_action"); action != "" {
			p.Fixes.Fstab.Action = action
		}

		if v, err := parseOptionalBool(get(row, "install_qga"), false); err != nil {
			return nil, fmt.Errorf("CSV line %d (%s) install_qga: %w", lineNo, key, err)
		} else if v {
			p.Fixes.GuestAgent.Enabled = true
			if mode := get(row, "qga_mode"); mode != "" {
				p.Fixes.GuestAgent.Mode = mode
			} else {
				p.Fixes.GuestAgent.Mode = QGAModeFirstBoot
			}
			p.Fixes.GuestAgent.RPMPVC = get(row, "qga_rpm_pvc")
			p.Options.WaitForAgent = true
		}

		if v, err := parseOptionalBool(get(row, "snapshot"), false); err != nil {
			return nil, fmt.Errorf("CSV line %d (%s) snapshot: %w", lineNo, key, err)
		} else {
			p.Options.SnapshotBefore = v
		}
		if v, err := parseOptionalBool(get(row, "selinux_relabel"), true); err != nil {
			return nil, fmt.Errorf("CSV line %d (%s) selinux_relabel: %w", lineNo, key, err)
		} else {
			p.Options.SelinuxRelabel = v
		}
		if v, err := parseOptionalBool(get(row, "restart_vm"), true); err != nil {
			return nil, fmt.Errorf("CSV line %d (%s) restart_vm: %w", lineNo, key, err)
		} else {
			p.Options.RestartVM = v
		}
		if raw := get(row, "wait_for_agent"); raw != "" {
			v, err := parseOptionalBool(raw, p.Options.WaitForAgent)
			if err != nil {
				return nil, fmt.Errorf("CSV line %d (%s) wait_for_agent: %w", lineNo, key, err)
			}
			p.Options.WaitForAgent = v
		}
		if v, err := parseOptionalBool(get(row, "use_kvm"), true); err != nil {
			return nil, fmt.Errorf("CSV line %d (%s) use_kvm: %w", lineNo, key, err)
		} else {
			p.Options.UseKVM = v
		}
		if img := get(row, "guestfs_image"); img != "" {
			p.Options.GuestfsImage = img
		}

		if err := p.Validate(); err != nil {
			return nil, fmt.Errorf("CSV line %d (%s): %w", lineNo, key, err)
		}
		plans = append(plans, p)
	}

	if len(plans) == 0 {
		return nil, fmt.Errorf("CSV contains no VM rows")
	}
	return plans, nil
}

func parseOptionalBool(raw string, def bool) (bool, error) {
	if raw == "" {
		return def, nil
	}
	switch strings.ToLower(raw) {
	case "true", "yes", "y", "1":
		return true, nil
	case "false", "no", "n", "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q (expected true/false/yes/no/1/0)", raw)
	}
}

var reportHeader = []string{
	"namespace",
	"vm_name",
	"pvc",
	"volume_mode",
	"status",
	"plan_hash",
	"changes_applied",
	"snapshot",
	"agent_connected",
	"duration_sec",
	"error",
}

func formatReportRow(r BulkReportRow) []string {
	return []string{
		r.Namespace,
		r.VMName,
		r.PVC,
		r.VolumeMode,
		r.Status,
		r.PlanHash,
		r.ChangesApplied,
		r.Snapshot,
		r.AgentConnected,
		strconv.FormatFloat(r.DurationSec, 'f', 1, 64),
		r.Error,
	}
}

// ReportWriter streams BulkReportRow entries incrementally to a CSV file (thread-safe).
type ReportWriter struct {
	mu sync.Mutex
	f  *os.File
	w  *csv.Writer
}

// NewReportWriter opens a report CSV file and writes its header immediately.
func NewReportWriter(path string) (*ReportWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	w := csv.NewWriter(f)
	if err := w.Write(reportHeader); err != nil {
		_ = f.Close()
		return nil, err
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &ReportWriter{f: f, w: w}, nil
}

// WriteRow appends and flushes one result row safely from concurrent workers.
func (rw *ReportWriter) WriteRow(r BulkReportRow) error {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if err := rw.w.Write(formatReportRow(r)); err != nil {
		return err
	}
	rw.w.Flush()
	return rw.w.Error()
}

// Close flushes and closes the underlying CSV file.
func (rw *ReportWriter) Close() error {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rw.w.Flush()
	err := rw.w.Error()
	closeErr := rw.f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// WriteBulkReport writes batch results to a CSV file.
func WriteBulkReport(path string, rows []BulkReportRow) error {
	rw, err := NewReportWriter(path)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := rw.WriteRow(r); err != nil {
			_ = rw.Close()
			return err
		}
	}
	return rw.Close()
}

// LoadFailedKeysFromReport returns the set of "namespace/vm_name" keys whose previous status
// was failed, partial, or cancelled.
func LoadFailedKeysFromReport(path string) (map[string]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cr := csv.NewReader(f)
	cr.TrimLeadingSpace = true
	cr.FieldsPerRecord = -1
	records, err := cr.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("read report CSV %s: %w", path, err)
	}
	if len(records) < 2 {
		return map[string]bool{}, nil
	}

	colIndex := make(map[string]int, len(records[0]))
	for i, h := range records[0] {
		colIndex[strings.ToLower(strings.TrimSpace(h))] = i
	}
	nsIdx, hasNS := colIndex["namespace"]
	vmIdx, hasVM := colIndex["vm_name"]
	stIdx, hasST := colIndex["status"]
	if !hasNS || !hasVM || !hasST {
		return nil, fmt.Errorf("report CSV %s is missing required columns namespace, vm_name, status", path)
	}

	retry := make(map[string]bool)
	for _, row := range records[1:] {
		if nsIdx >= len(row) || vmIdx >= len(row) || stIdx >= len(row) {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(row[stIdx]))
		if status == "failed" || status == "partial" || status == "cancelled" {
			key := strings.TrimSpace(row[nsIdx]) + "/" + strings.TrimSpace(row[vmIdx])
			retry[key] = true
		}
	}
	return retry, nil
}

// DefaultReportPath returns a timestamped CSV report filename.
func DefaultReportPath() string {
	return fmt.Sprintf("vmfix-report-%s.csv", time.Now().Format("20060102-150405"))
}
