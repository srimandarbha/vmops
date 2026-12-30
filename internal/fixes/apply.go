package fixes

import (
	"fmt"
	"strings"

	"github.com/sdarbha/vmops/internal/plan"
)

const (
	DefaultSecretMountPath = "/secret/rootpw"
	DefaultRPMPVCMountPath = "/qga-rpms"
)

// ApplyContext carries runtime paths resolved from Kubernetes before building the script.
type ApplyContext struct {
	DiskPath     string
	ResolvedMAC  string
	SecretPWPath string
	RPMPVCPath   string
}

// BuildApplyScript builds a single-pass bash script running inside a libguestfs-tools Job.
func BuildApplyScript(p *plan.RemediationPlan, ctx ApplyContext) (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	if ctx.DiskPath == "" {
		return "", fmt.Errorf("diskPath is required")
	}
	if ctx.SecretPWPath == "" {
		ctx.SecretPWPath = DefaultSecretMountPath
	}
	if ctx.RPMPVCPath == "" {
		ctx.RPMPVCPath = DefaultRPMPVCMountPath
	}

	var b strings.Builder
	b.WriteString("set -euo pipefail\n")
	b.WriteString("export LIBGUESTFS_BACKEND=direct\n")
	fmt.Fprintf(&b, "DISK=%s\n", shellQuote(ctx.DiskPath))
	b.WriteString("WORKDIR=$(mktemp -d /tmp/vmfix-apply.XXXXXX)\n")
	b.WriteString("trap 'rm -rf \"$WORKDIR\"' EXIT\n\n")
	b.WriteString(diskResolveSnippet())
	b.WriteByte('\n')

	var vcArgs []string
	vcArgs = append(vcArgs, "-a", "\"$DISK\"")

	// 1. Root password reset (read from Secret file, strip trailing CR/LF, never inlined in args).
	if p.Fixes.RootPassword.Enabled {
		fmt.Fprintf(&b, "if [ ! -f %s ]; then echo '[vmfix] ERROR: password secret file missing: %s' >&2; exit 1; fi\n",
			shellQuote(ctx.SecretPWPath), ctx.SecretPWPath)
		fmt.Fprintf(&b, "tr -d '\\r\\n' < %s > \"$WORKDIR/rootpw\"\n", shellQuote(ctx.SecretPWPath))
		b.WriteString("chmod 600 \"$WORKDIR/rootpw\"\n")
		b.WriteString("if [ ! -s \"$WORKDIR/rootpw\" ]; then echo '[vmfix] ERROR: password secret file is empty' >&2; exit 1; fi\n\n")
		vcArgs = append(vcArgs, "--root-password", "file:\"$WORKDIR/rootpw\"")
		if p.Fixes.RootPassword.ExpireOnFirstLogin {
			vcArgs = append(vcArgs, "--run-command", shellQuote("chage -d 0 root"))
		}
	}

	// 2. Network systemd .link file + optional RHEL 7/8/9 profile & udev sync.
	if p.Fixes.Network.Enabled {
		mac := p.Fixes.Network.MACAddress
		if mac == "" {
			mac = ctx.ResolvedMAC
		}
		if mac == "" {
			return "", fmt.Errorf("network fix enabled for %s but no MAC address could be resolved", p.Fixes.Network.InterfaceName)
		}
		linkPath := fmt.Sprintf("/etc/systemd/network/10-v2v-%s.link", p.Fixes.Network.InterfaceName)
		linkContent := fmt.Sprintf("[Match]\nMACAddress=%s\n\n[Link]\nName=%s\n", strings.ToLower(mac), p.Fixes.Network.InterfaceName)
		b.WriteString("cat <<'VMFIX_LINK_EOF' > \"$WORKDIR/net.link\"\n")
		b.WriteString(linkContent)
		b.WriteString("VMFIX_LINK_EOF\n\n")
		vcArgs = append(vcArgs, "--mkdir", "/etc/systemd/network")
		vcArgs = append(vcArgs, "--upload", fmt.Sprintf("\"$WORKDIR/net.link:%s\"", linkPath))
		if p.Fixes.Network.SyncProfiles {
			syncCmd := buildNetworkProfileSyncCommand(p.Fixes.Network.InterfaceName, strings.ToLower(mac))
			vcArgs = append(vcArgs, "--run-command", shellQuote(syncCmd))
		}
	}

	// 3. /etc/fstab transformation (pull -> transform locally with awk -> preserve original backup -> upload).
	if p.Fixes.Fstab.Action != "" && p.Fixes.Fstab.Action != plan.FstabActionNone {
		b.WriteString(buildFstabTransformScript(p.Fixes.Fstab, p.Options.ForceCriticalFstab))
		vcArgs = append(vcArgs, "--run-command", shellQuote("test -f /etc/fstab.vmfix.bak || cp -p /etc/fstab /etc/fstab.vmfix.bak"))
		vcArgs = append(vcArgs, "--upload", "\"$WORKDIR/fstab.new:/etc/fstab\"")
	}

	// 4. Kernel rollback (+ optional virtio initramfs safety check).
	if p.Fixes.Kernel.Enabled {
		target := p.Fixes.Kernel.TargetKernel
		kCmd := buildKernelCommand(target, p.Fixes.Kernel.RebuildInitramfs)
		vcArgs = append(vcArgs, "--run-command", shellQuote(kCmd))
	}

	// 5. qemu-guest-agent installation.
	if p.Fixes.GuestAgent.Enabled {
		switch p.Fixes.GuestAgent.Mode {
		case plan.QGAModeFirstBoot:
			fbScript := buildFirstBootScript(p.Fixes.Network.Enabled && p.Fixes.Network.ActivateOnBoot, p.Fixes.Network.InterfaceName)
			fbUnit := buildFirstBootUnit()
			b.WriteString("cat <<'VMFIX_FB_SCRIPT' > \"$WORKDIR/vmfix-firstboot.sh\"\n")
			b.WriteString(fbScript)
			b.WriteString("VMFIX_FB_SCRIPT\n\n")
			b.WriteString("cat <<'VMFIX_FB_UNIT' > \"$WORKDIR/vmfix-firstboot.service\"\n")
			b.WriteString(fbUnit)
			b.WriteString("VMFIX_FB_UNIT\n\n")
			vcArgs = append(vcArgs, "--mkdir", "/usr/local/sbin")
			vcArgs = append(vcArgs, "--upload", "\"$WORKDIR/vmfix-firstboot.sh:/usr/local/sbin/vmfix-firstboot.sh\"")
			vcArgs = append(vcArgs, "--chmod", "0755:/usr/local/sbin/vmfix-firstboot.sh")
			vcArgs = append(vcArgs, "--upload", "\"$WORKDIR/vmfix-firstboot.service:/etc/systemd/system/vmfix-firstboot.service\"")
			vcArgs = append(vcArgs, "--link", "/etc/systemd/system/vmfix-firstboot.service:/etc/systemd/system/multi-user.target.wants/vmfix-firstboot.service")
		case plan.QGAModeOfflineRPM:
			b.WriteString(fmt.Sprintf("if ! find %s -type f -name '*.rpm' | grep -q .; then\n  echo 'ERROR: no RPM files found under %s' >&2\n  exit 1\nfi\n\n", shellQuote(ctx.RPMPVCPath), ctx.RPMPVCPath))
			vcArgs = append(vcArgs, "--mkdir", "/tmp/vmfix-qga-rpms")
			vcArgs = append(vcArgs, "--copy-in", fmt.Sprintf("%s:/tmp/vmfix-qga-rpms", ctx.RPMPVCPath))
			vcArgs = append(vcArgs, "--run-command", shellQuote("RPMS=$(find /tmp/vmfix-qga-rpms -type f -name '*.rpm'); rpm -Uvh --replacepkgs $RPMS; systemctl enable qemu-guest-agent || true; rm -rf /tmp/vmfix-qga-rpms"))
		}
	} else if p.Fixes.Network.Enabled && p.Fixes.Network.ActivateOnBoot {
		// Still activate the renamed interface on first boot if requested.
		netScript := buildNetActivateScript(p.Fixes.Network.InterfaceName)
		netUnit := buildFirstBootUnit()
		b.WriteString("cat <<'VMFIX_FB_SCRIPT' > \"$WORKDIR/vmfix-firstboot.sh\"\n")
		b.WriteString(netScript)
		b.WriteString("VMFIX_FB_SCRIPT\n\n")
		b.WriteString("cat <<'VMFIX_FB_UNIT' > \"$WORKDIR/vmfix-firstboot.service\"\n")
		b.WriteString(netUnit)
		b.WriteString("VMFIX_FB_UNIT\n\n")
		vcArgs = append(vcArgs, "--mkdir", "/usr/local/sbin")
		vcArgs = append(vcArgs, "--upload", "\"$WORKDIR/vmfix-firstboot.sh:/usr/local/sbin/vmfix-firstboot.sh\"")
		vcArgs = append(vcArgs, "--chmod", "0755:/usr/local/sbin/vmfix-firstboot.sh")
		vcArgs = append(vcArgs, "--upload", "\"$WORKDIR/vmfix-firstboot.service:/etc/systemd/system/vmfix-firstboot.service\"")
		vcArgs = append(vcArgs, "--link", "/etc/systemd/system/vmfix-firstboot.service:/etc/systemd/system/multi-user.target.wants/vmfix-firstboot.service")
	}

	// 6. SELinux relabel once at the end.
	if p.Options.SelinuxRelabel {
		vcArgs = append(vcArgs, "--selinux-relabel")
	}

	b.WriteString("echo '[vmfix] Running virt-customize...'\n")
	b.WriteString("virt-customize")
	for _, a := range vcArgs {
		b.WriteString(" \\\n  ")
		b.WriteString(a)
	}
	b.WriteString("\n")
	b.WriteString("echo '[vmfix] Remediation completed successfully.'\n")
	return b.String(), nil
}

func buildFstabTransformScript(fix plan.FstabFix, forceCritical bool) string {
	var b strings.Builder
	b.WriteString("echo '[vmfix] Reading /etc/fstab from guest...'\n")
	b.WriteString("virt-cat --ro -a \"$DISK\" /etc/fstab > \"$WORKDIR/fstab.orig\"\n")
	b.WriteString("cp \"$WORKDIR/fstab.orig\" \"$WORKDIR/fstab.new\"\n")

	switch fix.Action {
	case plan.FstabActionNofailNonRoot:
		b.WriteString(`awk '
{
  if ($0 ~ /^[[:space:]]*#/ || $0 ~ /^[[:space:]]*$/) { print; next }
  if (NF < 4) { print; next }
  mp = $2
  fstype = $3
  opts = $4
  if (mp == "/" || mp == "/boot" || mp == "/boot/efi" || mp == "/usr" || fstype == "swap") {
    print; next
  }
  if (opts ~ /(^|,)nofail(,|$)/) {
    print; next
  }
  # Replace the 4th whitespace-delimited field while keeping rest of the line intact.
  newopts = opts ",nofail"
  out = ""
  pos = 1
  for (i = 1; i <= NF; i++) {
    if (i == 4) {
      $i = newopts
    }
    out = (i == 1 ? $i : out "\t" $i)
  }
  print out
}' "$WORKDIR/fstab.orig" > "$WORKDIR/fstab.new"
`)
	case plan.FstabActionCustom:
		for i, edit := range fix.Edits {
			tmpOut := fmt.Sprintf("$WORKDIR/fstab.step%d", i)
			switch edit.Operation {
			case plan.FstabOpComment:
				b.WriteString(buildFstabLineAwk(edit, forceCritical, "comment", tmpOut))
			case plan.FstabOpNofail:
				b.WriteString(buildFstabLineAwk(edit, forceCritical, "nofail", tmpOut))
			case plan.FstabOpReplace:
				b.WriteString(buildFstabReplaceAwk(edit, tmpOut))
			case plan.FstabOpAdd:
				qLine := shellQuote(edit.NewLine)
				fmt.Fprintf(&b, "grep -qxF -- %s \"$WORKDIR/fstab.new\" || printf '%%s\\n' %s >> \"$WORKDIR/fstab.new\"\n", qLine, qLine)
				continue
			}
			fmt.Fprintf(&b, "mv %s \"$WORKDIR/fstab.new\"\n", tmpOut)
		}
	}
	b.WriteByte('\n')
	return b.String()
}

func buildFstabLineAwk(edit plan.FstabEdit, forceCritical bool, op string, outPath string) string {
	cond := fmt.Sprintf("NR == %d", edit.LineNumber)
	if edit.LineNumber <= 0 {
		cond = fmt.Sprintf("index($0, %s) > 0", awkString(edit.Match))
	}
	critGuard := ""
	if op == "comment" && !forceCritical {
		critGuard = `if ($2 == "/" || $2 == "/boot" || $2 == "/boot/efi" || $2 == "/usr") { print "[vmfix] Refusing to comment critical mount " $2 > "/dev/stderr"; exit 1 }`
	}
	body := `print "#vmfix# " $0`
	if op == "nofail" {
		body = `if (NF >= 4 && $4 !~ /(^|,)nofail(,|$)/) { $4 = $4 ",nofail" }; print`
	}
	if critGuard != "" {
		body = critGuard + "; " + body
	}
	return fmt.Sprintf("awk '{ if (%s && $0 !~ /^[[:space:]]*#/) { %s } else { print } }' \"$WORKDIR/fstab.new\" > %s\n",
		cond, body, outPath)
}

func buildFstabReplaceAwk(edit plan.FstabEdit, outPath string) string {
	cond := fmt.Sprintf("NR == %d", edit.LineNumber)
	if edit.LineNumber <= 0 {
		cond = fmt.Sprintf("index($0, %s) > 0", awkString(edit.Match))
	}
	return fmt.Sprintf("awk -v nl=%s '{ if (%s) { print nl } else { print } }' \"$WORKDIR/fstab.new\" > %s\n",
		shellQuote(edit.NewLine), cond, outPath)
}

func buildNetworkProfileSyncCommand(iface, mac string) string {
	return fmt.Sprintf(`IFACE=%s; MAC=%s; `+
		`OS_VER=$(awk -F= '/^VERSION_ID=/{gsub(/"/,"",$2); print $2; exit}' /etc/os-release 2>/dev/null || true); `+
		`OS_MAJOR=$(printf '%%s' "$OS_VER" | awk -F. '{if ($1 ~ /^[0-9]+$/) print $1; else print 0}'); `+
		`echo "[vmfix] Network profile sync for $IFACE (MAC=$MAC, osMajor=$OS_MAJOR)"; `+
		`if [ -f /etc/udev/rules.d/70-persistent-net.rules ] && grep -qiF "$MAC" /etc/udev/rules.d/70-persistent-net.rules; then `+
		`  test -f /etc/udev/rules.d/70-persistent-net.rules.vmfix.bak || cp -p /etc/udev/rules.d/70-persistent-net.rules /etc/udev/rules.d/70-persistent-net.rules.vmfix.bak; `+
		`  awk -v m="$MAC" 'BEGIN{ml=tolower(m)} {if ($0 !~ /^[[:space:]]*#/ && index(tolower($0), ml)>0) print "#vmfix# " $0; else print}' /etc/udev/rules.d/70-persistent-net.rules > /etc/udev/rules.d/70-persistent-net.rules.tmp && mv /etc/udev/rules.d/70-persistent-net.rules.tmp /etc/udev/rules.d/70-persistent-net.rules; `+
		`  echo "[vmfix] Commented conflicting rule for $MAC in 70-persistent-net.rules"; `+
		`fi; `+
		`for f in /etc/sysconfig/network-scripts/ifcfg-*; do `+
		`  [ -f "$f" ] || continue; `+
		`  case "$f" in */ifcfg-lo|*.vmfix.bak) continue;; esac; `+
		`  if grep -qiE "^HWADDR=.*$MAC" "$f"; then `+
		`    test -f "${f}.vmfix.bak" || cp -p "$f" "${f}.vmfix.bak"; `+
		`    sed -i -E "s/^DEVICE=.*/DEVICE=$IFACE/; s/^NAME=.*/NAME=$IFACE/" "$f"; `+
		`    grep -q '^DEVICE=' "$f" || echo "DEVICE=$IFACE" >> "$f"; `+
		`    grep -q '^NAME=' "$f" || echo "NAME=$IFACE" >> "$f"; `+
		`    grep -q '^ONBOOT=' "$f" && sed -i -E 's/^ONBOOT=.*/ONBOOT=yes/' "$f" || echo 'ONBOOT=yes' >> "$f"; `+
		`    echo "[vmfix] Updated RHEL ifcfg profile: $f -> $IFACE"; `+
		`  fi; `+
		`done; `+
		`for f in /etc/NetworkManager/system-connections/*.nmconnection; do `+
		`  [ -f "$f" ] || continue; `+
		`  case "$f" in *.vmfix.bak) continue;; esac; `+
		`  if grep -qiE "^mac-address=.*$MAC" "$f"; then `+
		`    test -f "${f}.vmfix.bak" || cp -p "$f" "${f}.vmfix.bak"; `+
		`    if grep -q '^interface-name=' "$f"; then `+
		`      sed -i -E "s/^interface-name=.*/interface-name=$IFACE/" "$f"; `+
		`    else `+
		`      sed -i "/^\[connection\]/a interface-name=$IFACE" "$f"; `+
		`    fi; `+
		`    chmod 600 "$f"; `+
		`    echo "[vmfix] Updated NetworkManager keyfile: $f -> $IFACE"; `+
		`  fi; `+
		`done`,
		shellQuote(iface), shellQuote(mac))
}

func buildKernelCommand(target string, rebuildInitramfs bool) string {
	var parts []string
	vmlinuz := fmt.Sprintf("/boot/vmlinuz-%s", target)
	parts = append(parts, fmt.Sprintf("if [ ! -f %s ]; then echo 'ERROR: kernel not found: %s' >&2; exit 1; fi", shellQuote(vmlinuz), vmlinuz))
	parts = append(parts, fmt.Sprintf(
		"if command -v grubby >/dev/null 2>&1; then grubby --set-default=%s; "+
			"elif command -v grub2-set-default >/dev/null 2>&1; then "+
			"GRUB_CFG=\"\"; for p in /boot/efi/EFI/redhat/grub.cfg /boot/efi/EFI/*/grub.cfg /boot/grub2/grub.cfg; do if [ -f \"$p\" ]; then GRUB_CFG=\"$p\"; break; fi; done; "+
			"if [ -z \"$GRUB_CFG\" ]; then echo 'ERROR: no grub.cfg found (checked UEFI and BIOS paths)' >&2; exit 1; fi; "+
			"ENTRY=$(grep -E '^menuentry ' \"$GRUB_CFG\" | grep -F %s | head -n1 | cut -d\"'\" -f2); "+
			"if [ -n \"$ENTRY\" ]; then grub2-set-default \"$ENTRY\"; else echo \"ERROR: matching grub2 menuentry not found in $GRUB_CFG\" >&2; exit 1; fi; "+
			"else echo 'ERROR: neither grubby nor grub2-set-default found' >&2; exit 1; fi",
		shellQuote(vmlinuz), shellQuote(target),
	))
	if rebuildInitramfs {
		initramfs := fmt.Sprintf("/boot/initramfs-%s.img", target)
		parts = append(parts, fmt.Sprintf(
			"if command -v dracut >/dev/null 2>&1 && command -v lsinitrd >/dev/null 2>&1; then "+
				"if [ ! -f %s ] || ! lsinitrd %s 2>/dev/null | grep -q virtio_blk; then "+
				"dracut -f --add-drivers 'virtio_blk virtio_scsi virtio_pci virtio_net' %s %s; "+
				"fi; fi",
			shellQuote(initramfs), shellQuote(initramfs), shellQuote(initramfs), shellQuote(target),
		))
	}
	return strings.Join(parts, "; ")
}

func buildFirstBootUnit() string {
	return `[Unit]
Description=oc-vmfix one-shot post-migration remediation
After=NetworkManager.service
Wants=NetworkManager.service

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/vmfix-firstboot.sh
StandardOutput=journal+console
StandardError=journal+console

[Install]
WantedBy=multi-user.target
`
}

func buildFirstBootScript(activateNet bool, iface string) string {
	var b strings.Builder
	b.WriteString("#!/bin/bash\n")
	b.WriteString("set -uo pipefail\n")
	b.WriteString("LOG=/var/log/vmfix-firstboot.log\n")
	b.WriteString("exec >>\"$LOG\" 2>&1\n")
	b.WriteString("echo \"[vmfix-firstboot] Started at $(date -Is)\"\n")
	if activateNet && iface != "" {
		fmt.Fprintf(&b, "if command -v nmcli >/dev/null 2>&1; then\n")
		fmt.Fprintf(&b, "  nmcli conn reload || true\n")
		fmt.Fprintf(&b, "  nmcli conn up %s || nmcli dev connect %s || true\n", shellQuote(iface), shellQuote(iface))
		fmt.Fprintf(&b, "fi\n")
	}
	b.WriteString(`install_ok=0
for attempt in 1 2 3; do
  if command -v dnf >/dev/null 2>&1; then
    dnf install -y qemu-guest-agent && install_ok=1 && break
  elif command -v yum >/dev/null 2>&1; then
    yum install -y qemu-guest-agent && install_ok=1 && break
  elif command -v apt-get >/dev/null 2>&1; then
    apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y qemu-guest-agent && install_ok=1 && break
  else
    break
  fi
  echo "[vmfix-firstboot] Package install attempt $attempt failed; retrying in 10s..."
  sleep 10
done
if [ "$install_ok" -ne 1 ] && ! (rpm -q qemu-guest-agent >/dev/null 2>&1 || dpkg -s qemu-guest-agent >/dev/null 2>&1); then
  echo "[vmfix-firstboot] ERROR: qemu-guest-agent install failed after retries" >&2
  exit 1
fi
if systemctl enable --now qemu-guest-agent; then
  echo "[vmfix-firstboot] qemu-guest-agent enabled and started"
  systemctl disable vmfix-firstboot.service || true
  rm -f /etc/systemd/system/vmfix-firstboot.service /usr/local/sbin/vmfix-firstboot.sh
else
  echo "[vmfix-firstboot] ERROR: failed to enable/start qemu-guest-agent" >&2
  exit 1
fi
`)
	return b.String()
}

func buildNetActivateScript(iface string) string {
	return fmt.Sprintf(`#!/bin/bash
set -uo pipefail
LOG=/var/log/vmfix-firstboot.log
exec >>"$LOG" 2>&1
echo "[vmfix-firstboot] Activating network %s at $(date -Is)"
if command -v nmcli >/dev/null 2>&1; then
  nmcli conn reload || true
  nmcli conn up %s || nmcli dev connect %s || true
fi
systemctl disable vmfix-firstboot.service || true
rm -f /etc/systemd/system/vmfix-firstboot.service /usr/local/sbin/vmfix-firstboot.sh
`, shellQuote(iface), shellQuote(iface), shellQuote(iface))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func diskResolveSnippet() string {
	return `if [ ! -e "$DISK" ] && [ "$DISK" = "/disks/disk.img" ] && [ -d /disks ]; then
  mapfile -t candidates < <(find /disks -maxdepth 2 -type f \( -name '*.img' -o -name '*.raw' -o -name '*.qcow2' \))
  if [ "${#candidates[@]}" -eq 1 ]; then
    DISK="${candidates[0]}"
    echo "[vmfix] Auto-detected Filesystem PVC disk image: $DISK"
  else
    echo "[vmfix] ERROR: /disks/disk.img not found and found ${#candidates[@]} candidate disk image(s) under /disks:" >&2
    ls -la /disks >&2 || true
    exit 1
  fi
fi
`
}

func awkString(s string) string {
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}
