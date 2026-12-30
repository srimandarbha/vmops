package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	APIVersion = "vmfix.vmops.io/v1alpha1"
	Kind       = "RemediationPlan"

	FstabActionNone          = "none"
	FstabActionNofailNonRoot = "nofail-nonroot"
	FstabActionCustom        = "custom"

	FstabOpComment = "comment"
	FstabOpNofail  = "nofail"
	FstabOpReplace = "replace"
	FstabOpAdd     = "add"

	QGAModeFirstBoot  = "firstboot"
	QGAModeOfflineRPM = "offline-rpm"
)

var (
	macRegex   = regexp.MustCompile(`^([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}$`)
	ifaceRegex = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	kverRegex  = regexp.MustCompile(`^[a-zA-Z0-9._+\-]+$`)
)

// RemediationPlan defines all offline/first-boot fixes to apply to a single VM.
type RemediationPlan struct {
	APIVersion string   `yaml:"apiVersion" json:"apiVersion"`
	Kind       string   `yaml:"kind" json:"kind"`
	Metadata   Metadata `yaml:"metadata" json:"metadata"`
	Options    Options  `yaml:"options" json:"options"`
	Fixes      Fixes    `yaml:"fixes" json:"fixes"`
}

type Metadata struct {
	Namespace string `yaml:"namespace" json:"namespace"`
	VMName    string `yaml:"vmName" json:"vmName"`
}

type Options struct {
	SnapshotBefore      bool   `yaml:"snapshotBefore" json:"snapshotBefore"`
	RestartVM           bool   `yaml:"restartVM" json:"restartVM"`
	WaitForAgent        bool   `yaml:"waitForAgent" json:"waitForAgent"`
	AgentTimeoutSeconds int    `yaml:"agentTimeoutSeconds" json:"agentTimeoutSeconds"`
	SelinuxRelabel      bool   `yaml:"selinuxRelabel" json:"selinuxRelabel"`
	UseKVM              bool   `yaml:"useKVM" json:"useKVM"`
	GuestfsImage        string `yaml:"guestfsImage,omitempty" json:"guestfsImage,omitempty"`
	ForceCriticalFstab  bool   `yaml:"forceCriticalFstab,omitempty" json:"forceCriticalFstab,omitempty"`
	JobTimeoutSeconds   int    `yaml:"jobTimeoutSeconds,omitempty" json:"jobTimeoutSeconds,omitempty"`
}

type Fixes struct {
	RootPassword RootPasswordFix `yaml:"rootPassword" json:"rootPassword"`
	Network      NetworkFix      `yaml:"network" json:"network"`
	Kernel       KernelFix       `yaml:"kernel" json:"kernel"`
	Fstab        FstabFix        `yaml:"fstab" json:"fstab"`
	GuestAgent   GuestAgentFix   `yaml:"guestAgent" json:"guestAgent"`
}

type RootPasswordFix struct {
	Enabled            bool   `yaml:"enabled" json:"enabled"`
	ExpireOnFirstLogin bool   `yaml:"expireOnFirstLogin" json:"expireOnFirstLogin"`
	Version            string `yaml:"version,omitempty" json:"version,omitempty"`
}

type NetworkFix struct {
	Enabled        bool   `yaml:"enabled" json:"enabled"`
	InterfaceName  string `yaml:"interfaceName" json:"interfaceName"`
	MACAddress     string `yaml:"macAddress,omitempty" json:"macAddress,omitempty"`
	ActivateOnBoot bool   `yaml:"activateOnBoot" json:"activateOnBoot"`
	SyncProfiles   bool   `yaml:"syncProfiles" json:"syncProfiles"`
}

type KernelFix struct {
	Enabled          bool   `yaml:"enabled" json:"enabled"`
	TargetKernel     string `yaml:"targetKernel,omitempty" json:"targetKernel,omitempty"`
	RebuildInitramfs bool   `yaml:"rebuildInitramfs" json:"rebuildInitramfs"`
}

type FstabFix struct {
	Action string      `yaml:"action" json:"action"`
	Edits  []FstabEdit `yaml:"edits,omitempty" json:"edits,omitempty"`
}

type FstabEdit struct {
	// LineNumber is 1-indexed when selected from InspectionResult (optional).
	LineNumber int    `yaml:"lineNumber,omitempty" json:"lineNumber,omitempty"`
	Match      string `yaml:"match,omitempty" json:"match,omitempty"`
	Operation  string `yaml:"operation" json:"operation"`
	NewLine    string `yaml:"newLine,omitempty" json:"newLine,omitempty"`
}

type GuestAgentFix struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Mode    string `yaml:"mode,omitempty" json:"mode,omitempty"`
	RPMPVC  string `yaml:"rpmPVC,omitempty" json:"rpmPVC,omitempty"`
}

// InspectionResult is the JSON structure returned by the read-only guestfs inspect Job.
type InspectionResult struct {
	OSRelease             string       `json:"osRelease"`
	OSVersionID           string       `json:"osVersionId,omitempty"`
	OSMajorVersion        int          `json:"osMajorVersion,omitempty"`
	OSPrettyName          string       `json:"osPrettyName"`
	SELinuxMode           string       `json:"selinuxMode"`
	DefaultKernel         string       `json:"defaultKernel"`
	GRUBConfigPath        string       `json:"grubConfigPath,omitempty"`
	Kernels               []KernelInfo `json:"kernels"`
	FstabLines            []string     `json:"fstabLines"`
	LinkFiles             []LinkFile   `json:"linkFiles"`
	NetworkConfigStyle    string       `json:"networkConfigStyle,omitempty"`
	IfcfgFiles            []string     `json:"ifcfgFiles,omitempty"`
	NMConnectionFiles     []string     `json:"nmConnectionFiles,omitempty"`
	HasPersistentNetRules bool         `json:"hasPersistentNetRules"`
	QGAInstalled          bool         `json:"qgaInstalled"`
	QGAEnabled            bool         `json:"qgaEnabled"`
	UsesBLS               bool         `json:"usesBLS"`
	NetworkManagerUp      bool         `json:"networkManagerInstalled"`
}

type KernelInfo struct {
	Index   int    `json:"index"`
	Version string `json:"version"`
	Path    string `json:"path"`
	Title   string `json:"title,omitempty"`
	Default bool   `json:"default"`
}

type LinkFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// NewDefaultPlan creates a plan populated with safe defaults.
func NewDefaultPlan(namespace, vmName string) *RemediationPlan {
	return &RemediationPlan{
		APIVersion: APIVersion,
		Kind:       Kind,
		Metadata: Metadata{
			Namespace: namespace,
			VMName:    vmName,
		},
		Options: Options{
			SnapshotBefore:      false,
			RestartVM:           true,
			WaitForAgent:        false,
			AgentTimeoutSeconds: 300,
			SelinuxRelabel:      true,
			UseKVM:              true,
			JobTimeoutSeconds:   900,
		},
		Fixes: Fixes{
			Network: NetworkFix{
				ActivateOnBoot: true,
				SyncProfiles:   true,
			},
			Fstab: FstabFix{
				Action: FstabActionNone,
			},
			GuestAgent: GuestAgentFix{
				Mode: QGAModeFirstBoot,
			},
		},
	}
}

// HasChanges returns true if at least one remediation action is enabled.
func (p *RemediationPlan) HasChanges() bool {
	return p.Fixes.RootPassword.Enabled ||
		p.Fixes.Network.Enabled ||
		p.Fixes.Kernel.Enabled ||
		(p.Fixes.Fstab.Action != "" && p.Fixes.Fstab.Action != FstabActionNone) ||
		p.Fixes.GuestAgent.Enabled
}

// EnabledFixNames returns a concise list of enabled fix labels (for logs and CSV reports).
func (p *RemediationPlan) EnabledFixNames() []string {
	var names []string
	if p.Fixes.RootPassword.Enabled {
		if p.Fixes.RootPassword.ExpireOnFirstLogin {
			names = append(names, "root-pw(expire)")
		} else {
			names = append(names, "root-pw")
		}
	}
	if p.Fixes.Network.Enabled {
		names = append(names, fmt.Sprintf("net(%s)", p.Fixes.Network.InterfaceName))
	}
	if p.Fixes.Kernel.Enabled {
		names = append(names, fmt.Sprintf("kernel(%s)", p.Fixes.Kernel.TargetKernel))
	}
	if p.Fixes.Fstab.Action != "" && p.Fixes.Fstab.Action != FstabActionNone {
		names = append(names, fmt.Sprintf("fstab(%s)", p.Fixes.Fstab.Action))
	}
	if p.Fixes.GuestAgent.Enabled {
		names = append(names, fmt.Sprintf("qga(%s)", p.Fixes.GuestAgent.Mode))
	}
	return names
}

// Validate checks plan fields for safety and correctness.
func (p *RemediationPlan) Validate() error {
	if strings.TrimSpace(p.Metadata.VMName) == "" {
		return fmt.Errorf("metadata.vmName is required")
	}
	if p.Options.AgentTimeoutSeconds <= 0 {
		p.Options.AgentTimeoutSeconds = 300
	}
	if p.Options.JobTimeoutSeconds <= 0 {
		p.Options.JobTimeoutSeconds = 900
	}

	if p.Fixes.Network.Enabled {
		if strings.TrimSpace(p.Fixes.Network.InterfaceName) == "" {
			return fmt.Errorf("fixes.network.interfaceName is required when network fix is enabled")
		}
		if !ifaceRegex.MatchString(p.Fixes.Network.InterfaceName) {
			return fmt.Errorf("invalid interface name %q", p.Fixes.Network.InterfaceName)
		}
		if p.Fixes.Network.MACAddress != "" && !macRegex.MatchString(p.Fixes.Network.MACAddress) {
			return fmt.Errorf("invalid MAC address %q (expected format xx:xx:xx:xx:xx:xx)", p.Fixes.Network.MACAddress)
		}
	}

	if p.Fixes.Kernel.Enabled {
		if strings.TrimSpace(p.Fixes.Kernel.TargetKernel) == "" {
			return fmt.Errorf("fixes.kernel.targetKernel is required when kernel fix is enabled")
		}
		if !kverRegex.MatchString(p.Fixes.Kernel.TargetKernel) {
			return fmt.Errorf("invalid kernel version %q", p.Fixes.Kernel.TargetKernel)
		}
	}

	if p.Fixes.Fstab.Action == "" {
		p.Fixes.Fstab.Action = FstabActionNone
	}
	switch p.Fixes.Fstab.Action {
	case FstabActionNone, FstabActionNofailNonRoot:
	case FstabActionCustom:
		if len(p.Fixes.Fstab.Edits) == 0 {
			return fmt.Errorf("fixes.fstab.edits must not be empty when action is %q", FstabActionCustom)
		}
		for i, edit := range p.Fixes.Fstab.Edits {
			if err := validateFstabEdit(edit, p.Options.ForceCriticalFstab); err != nil {
				return fmt.Errorf("fixes.fstab.edits[%d]: %w", i, err)
			}
		}
	default:
		return fmt.Errorf("unsupported fstab action %q (allowed: none, nofail-nonroot, custom)", p.Fixes.Fstab.Action)
	}

	if p.Fixes.GuestAgent.Enabled {
		if p.Fixes.GuestAgent.Mode == "" {
			p.Fixes.GuestAgent.Mode = QGAModeFirstBoot
		}
		switch p.Fixes.GuestAgent.Mode {
		case QGAModeFirstBoot:
		case QGAModeOfflineRPM:
			if strings.TrimSpace(p.Fixes.GuestAgent.RPMPVC) == "" {
				return fmt.Errorf("fixes.guestAgent.rpmPVC is required when mode is %q", QGAModeOfflineRPM)
			}
		default:
			return fmt.Errorf("unsupported guestAgent mode %q (allowed: firstboot, offline-rpm)", p.Fixes.GuestAgent.Mode)
		}
	}

	return nil
}

func validateFstabEdit(edit FstabEdit, forceCritical bool) error {
	switch edit.Operation {
	case FstabOpComment, FstabOpNofail:
		if edit.LineNumber <= 0 && strings.TrimSpace(edit.Match) == "" {
			return fmt.Errorf("operation %q requires either lineNumber or match", edit.Operation)
		}
		if edit.Operation == FstabOpComment && !forceCritical && isCriticalMountTarget(edit.Match) {
			return fmt.Errorf("refusing to comment out critical mount %q without forceCriticalFstab=true", edit.Match)
		}
	case FstabOpReplace:
		if edit.LineNumber <= 0 && strings.TrimSpace(edit.Match) == "" {
			return fmt.Errorf("operation %q requires either lineNumber or match", edit.Operation)
		}
		if strings.TrimSpace(edit.NewLine) == "" {
			return fmt.Errorf("operation %q requires newLine", edit.Operation)
		}
	case FstabOpAdd:
		if strings.TrimSpace(edit.NewLine) == "" {
			return fmt.Errorf("operation %q requires newLine", edit.Operation)
		}
		fields := strings.Fields(edit.NewLine)
		if len(fields) < 4 {
			return fmt.Errorf("new fstab line %q has fewer than 4 fields", edit.NewLine)
		}
	default:
		return fmt.Errorf("unsupported fstab operation %q (allowed: comment, nofail, replace, add)", edit.Operation)
	}
	return nil
}

// IsCriticalMountLine returns true if an /etc/fstab line mounts /, /boot, /boot/efi, or /usr.
func IsCriticalMountLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return false
	}
	return isCriticalMountPoint(fields[1])
}

func isCriticalMountTarget(match string) bool {
	m := strings.TrimSpace(match)
	if isCriticalMountPoint(m) {
		return true
	}
	fields := strings.Fields(m)
	if len(fields) >= 2 && isCriticalMountPoint(fields[1]) {
		return true
	}
	return false
}

func isCriticalMountPoint(mp string) bool {
	switch mp {
	case "/", "/boot", "/boot/efi", "/usr":
		return true
	default:
		return false
	}
}

// PlanHash computes a deterministic SHA-256 fingerprint of the desired remediation state
// (excluding runtime-only fields like timeouts or image overrides) for idempotency checks.
func (p *RemediationPlan) PlanHash() string {
	type hashPayload struct {
		Metadata       Metadata `json:"metadata"`
		Fixes          Fixes    `json:"fixes"`
		SelinuxRelabel bool     `json:"selinuxRelabel"`
	}
	payload := hashPayload{
		Metadata:       p.Metadata,
		Fixes:          p.Fixes,
		SelinuxRelabel: p.Options.SelinuxRelabel,
	}
	b, _ := json.Marshal(payload)
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:16])
}

// Summary returns a human-readable preview of the plan.
func (p *RemediationPlan) Summary(resolvedPVC, volumeMode, resolvedMAC string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "VM:          %s/%s\n", p.Metadata.Namespace, p.Metadata.VMName)
	if resolvedPVC != "" {
		fmt.Fprintf(&b, "Boot PVC:    %s (%s)\n", resolvedPVC, volumeMode)
	}
	if p.Options.SnapshotBefore {
		fmt.Fprintf(&b, "Snapshot:    yes (VolumeSnapshot before disk mutation)\n")
	} else {
		fmt.Fprintf(&b, "Snapshot:    no\n")
	}
	fmt.Fprintf(&b, "SELinux:     relabel=%v\n", p.Options.SelinuxRelabel)
	fmt.Fprintf(&b, "KVM:         enabled=%v\n", p.Options.UseKVM)
	fmt.Fprintf(&b, "Restart VM:  %v\n", p.Options.RestartVM)
	b.WriteString("Fixes:\n")
	if p.Fixes.RootPassword.Enabled {
		fmt.Fprintf(&b, "  - Root password reset (expire on first login: %v, delivered via Secret)\n", p.Fixes.RootPassword.ExpireOnFirstLogin)
	}
	if p.Fixes.Network.Enabled {
		mac := p.Fixes.Network.MACAddress
		if mac == "" {
			mac = resolvedMAC
		}
		if mac == "" {
			mac = "<auto-detect from VM>"
		}
		fmt.Fprintf(&b, "  - Network link: /etc/systemd/network/10-v2v-%s.link (MAC=%s, syncProfiles=%v, activateOnBoot=%v)\n",
			p.Fixes.Network.InterfaceName, mac, p.Fixes.Network.SyncProfiles, p.Fixes.Network.ActivateOnBoot)
	}
	if p.Fixes.Kernel.Enabled {
		fmt.Fprintf(&b, "  - Kernel rollback: default -> %s (rebuildInitramfs=%v)\n",
			p.Fixes.Kernel.TargetKernel, p.Fixes.Kernel.RebuildInitramfs)
	}
	if p.Fixes.Fstab.Action != "" && p.Fixes.Fstab.Action != FstabActionNone {
		fmt.Fprintf(&b, "  - /etc/fstab: action=%s", p.Fixes.Fstab.Action)
		if len(p.Fixes.Fstab.Edits) > 0 {
			fmt.Fprintf(&b, " (%d edits)", len(p.Fixes.Fstab.Edits))
		}
		b.WriteByte('\n')
		for _, e := range p.Fixes.Fstab.Edits {
			target := e.Match
			if e.LineNumber > 0 {
				target = fmt.Sprintf("line %d", e.LineNumber)
			}
			if e.Operation == FstabOpAdd {
				fmt.Fprintf(&b, "      + add: %s\n", e.NewLine)
			} else if e.Operation == FstabOpReplace {
				fmt.Fprintf(&b, "      ~ replace %s -> %s\n", target, e.NewLine)
			} else {
				fmt.Fprintf(&b, "      ~ %s %s\n", e.Operation, target)
			}
		}
	}
	if p.Fixes.GuestAgent.Enabled {
		extra := ""
		if p.Fixes.GuestAgent.Mode == QGAModeOfflineRPM {
			extra = fmt.Sprintf(", rpmPVC=%s", p.Fixes.GuestAgent.RPMPVC)
		}
		fmt.Fprintf(&b, "  - qemu-guest-agent: mode=%s%s (waitForAgent=%v)\n",
			p.Fixes.GuestAgent.Mode, extra, p.Options.WaitForAgent)
	}
	if !p.HasChanges() {
		b.WriteString("  (none selected)\n")
	}
	return b.String()
}

// LoadPlan reads a RemediationPlan from a YAML or JSON file.
func LoadPlan(path string) (*RemediationPlan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p := NewDefaultPlan("", "")
	if strings.EqualFold(filepath.Ext(path), ".json") {
		if err := json.Unmarshal(data, p); err != nil {
			return nil, fmt.Errorf("parse JSON plan %s: %w", path, err)
		}
	} else {
		if err := yaml.Unmarshal(data, p); err != nil {
			return nil, fmt.Errorf("parse YAML plan %s: %w", path, err)
		}
	}
	if p.APIVersion == "" {
		p.APIVersion = APIVersion
	}
	if p.Kind == "" {
		p.Kind = Kind
	}
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("invalid plan %s: %w", path, err)
	}
	return p, nil
}

// SavePlan writes a RemediationPlan to a YAML or JSON file.
func SavePlan(path string, p *RemediationPlan) error {
	var data []byte
	var err error
	if strings.EqualFold(filepath.Ext(path), ".json") {
		data, err = json.MarshalIndent(p, "", "  ")
	} else {
		data, err = yaml.Marshal(p)
	}
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
