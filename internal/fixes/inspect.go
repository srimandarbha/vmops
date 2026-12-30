package fixes

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sdarbha/vmops/internal/plan"
)

const (
	InspectBeginMarker = "__VMFIX_INSPECT_BEGIN__"
	InspectEndMarker   = "__VMFIX_INSPECT_END__"
)

// BuildInspectScript generates a read-only libguestfs shell script that inspects
// the attached VM disk and prints a JSON InspectionResult between markers.
func BuildInspectScript(diskPath string) string {
	return fmt.Sprintf(`set -euo pipefail
DISK=%s
WORKDIR=$(mktemp -d /tmp/vmfix-inspect.XXXXXX)
trap 'rm -rf "$WORKDIR"' EXIT

%s
export LIBGUESTFS_BACKEND=direct

# Collect read-only files/metadata from the guest.
if ! guestfish --ro -a "$DISK" -i <<'GFEOF' > "$WORKDIR/raw.txt" 2>"$WORKDIR/gf.err"; then
echo "===OS_RELEASE==="
-cat /etc/os-release
echo "===SELINUX==="
-cat /etc/selinux/config
echo "===FSTAB==="
-cat /etc/fstab
echo "===LINK_LIST==="
-glob ls /etc/systemd/network/*.link
echo "===IFCFG_LIST==="
-sh "ls -1 /etc/sysconfig/network-scripts/ifcfg-* 2>/dev/null | grep -v '/ifcfg-lo$' || true"
echo "===NMCONN_LIST==="
-sh "ls -1 /etc/NetworkManager/system-connections/*.nmconnection 2>/dev/null || true"
echo "===PERSISTENT_NET_RULES==="
-sh "test -f /etc/udev/rules.d/70-persistent-net.rules && echo yes || echo no"
echo "===GRUB_CFG==="
-sh "for p in /boot/efi/EFI/redhat/grub.cfg /boot/efi/EFI/*/grub.cfg /boot/grub2/grub.cfg; do if [ -f \"$p\" ]; then echo \"$p\"; break; fi; done"
echo "===GRUB_DEFAULT==="
-sh "command -v grubby >/dev/null 2>&1 && grubby --default-kernel || true"
echo "===GRUB_INFO==="
-sh "command -v grubby >/dev/null 2>&1 && grubby --info=ALL || true"
echo "===BLS_CHECK==="
-sh "test -d /boot/loader/entries && ls -1 /boot/loader/entries/*.conf >/dev/null 2>&1 && echo yes || echo no"
echo "===VMLINUZ_LIST==="
-sh "ls -1 /boot/vmlinuz-* 2>/dev/null | grep -v rescue || true"
echo "===QGA_INSTALLED==="
-sh "(rpm -q qemu-guest-agent >/dev/null 2>&1 || dpkg -s qemu-guest-agent >/dev/null 2>&1) && echo yes || echo no"
echo "===QGA_ENABLED==="
-sh "(test -L /etc/systemd/system/multi-user.target.wants/qemu-guest-agent.service || test -L /etc/systemd/system/dev-virtio\\x2dports-org.qemu.guest_agent.0.device.wants/qemu-guest-agent.service) && echo yes || echo no"
echo "===NM_INSTALLED==="
-sh "command -v nmcli >/dev/null 2>&1 && echo yes || echo no"
GFEOF
  echo "[vmfix] ERROR: guestfish failed to inspect $DISK" >&2
  cat "$WORKDIR/gf.err" >&2 || true
  exit 1
fi

if ! grep -q '^===OS_RELEASE===$' "$WORKDIR/raw.txt" || [ -z "$(awk '/^===OS_RELEASE===$/{flag=1;next}/^===/{flag=0}flag && NF{print; exit}' "$WORKDIR/raw.txt")" ]; then
  if [ -z "$(awk '/^===FSTAB===$/{flag=1;next}/^===/{flag=0}flag && NF{print; exit}' "$WORKDIR/raw.txt")" ]; then
    echo "[vmfix] ERROR: guestfs mounted $DISK but read neither /etc/os-release nor /etc/fstab" >&2
    cat "$WORKDIR/gf.err" >&2 || true
    exit 1
  fi
fi

# Pull content of any .link files separately so formatting is exact.
mkdir -p "$WORKDIR/links"
awk '/^===LINK_LIST===$/{flag=1;next}/^===/{flag=0}flag && NF{print}' "$WORKDIR/raw.txt" | while read -r lf; do
  base=$(basename "$lf")
  virt-cat --ro -a "$DISK" "$lf" > "$WORKDIR/links/$base" 2>/dev/null || true
done

json_escape() {
  local s="$1"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//$'\n'/\\n}"
  s="${s//$'\r'/}"
  s="${s//$'\t'/\\t}"
  printf '"%%s"' "$s"
}

section() {
  local name="$1"
  awk -v s="===${name}===" '$0==s{flag=1;next}/^===.*===$/{flag=0}flag' "$WORKDIR/raw.txt"
}

os_id=$(section OS_RELEASE | awk -F= '/^ID=/{gsub(/"/,"",$2); print $2; exit}')
os_ver_id=$(section OS_RELEASE | awk -F= '/^VERSION_ID=/{gsub(/"/,"",$2); print $2; exit}')
os_major=$(printf '%%s' "$os_ver_id" | awk -F. '{if ($1 ~ /^[0-9]+$/) print $1; else print 0}')
os_pretty=$(section OS_RELEASE | awk -F= '/^PRETTY_NAME=/{gsub(/"/,"",$2); print $2; exit}')
selinux=$(section SELINUX | awk -F= '/^SELINUX=/{print $2; exit}')
grub_cfg=$(section GRUB_CFG | head -n1 | tr -d '[:space:]')
grub_def=$(section GRUB_DEFAULT | head -n1 | tr -d '[:space:]')
uses_bls=$(section BLS_CHECK | head -n1 | tr -d '[:space:]')
pnet_rules=$(section PERSISTENT_NET_RULES | head -n1 | tr -d '[:space:]')
qga_inst=$(section QGA_INSTALLED | head -n1 | tr -d '[:space:]')
qga_en=$(section QGA_ENABLED | head -n1 | tr -d '[:space:]')
nm_inst=$(section NM_INSTALLED | head -n1 | tr -d '[:space:]')

has_ifcfg=0
if [ -n "$(section IFCFG_LIST | head -n1)" ]; then has_ifcfg=1; fi
has_nmconn=0
if [ -n "$(section NMCONN_LIST | head -n1)" ]; then has_nmconn=1; fi
net_style="unknown"
if [ $has_ifcfg -eq 1 ] && [ $has_nmconn -eq 1 ]; then
  net_style="mixed"
elif [ $has_ifcfg -eq 1 ]; then
  net_style="ifcfg"
elif [ $has_nmconn -eq 1 ]; then
  net_style="nmconnection"
fi

echo %s
printf '{\n'
printf '  "osRelease": %%s,\n' "$(json_escape "$os_id")"
printf '  "osVersionId": %%s,\n' "$(json_escape "$os_ver_id")"
printf '  "osMajorVersion": %%s,\n' "${os_major:-0}"
printf '  "osPrettyName": %%s,\n' "$(json_escape "$os_pretty")"
printf '  "selinuxMode": %%s,\n' "$(json_escape "$selinux")"
printf '  "defaultKernel": %%s,\n' "$(json_escape "$grub_def")"
printf '  "grubConfigPath": %%s,\n' "$(json_escape "$grub_cfg")"
printf '  "networkConfigStyle": %%s,\n' "$(json_escape "$net_style")"
printf '  "hasPersistentNetRules": %%s,\n' "$( [ "$pnet_rules" = "yes" ] && echo true || echo false )"
printf '  "usesBLS": %%s,\n' "$( [ "$uses_bls" = "yes" ] && echo true || echo false )"
printf '  "qgaInstalled": %%s,\n' "$( [ "$qga_inst" = "yes" ] && echo true || echo false )"
printf '  "qgaEnabled": %%s,\n' "$( [ "$qga_en" = "yes" ] && echo true || echo false )"
printf '  "networkManagerInstalled": %%s,\n' "$( [ "$nm_inst" = "yes" ] && echo true || echo false )"

# ifcfg files array
printf '  "ifcfgFiles": ['
iffirst=1
while IFS= read -r line; do
  [ -n "$line" ] || continue
  [ $iffirst -eq 1 ] || printf ','
  iffirst=0
  printf '\n    %%s' "$(json_escape "$line")"
done < <(section IFCFG_LIST)
printf '\n  ],\n'

# nmconnection files array
printf '  "nmConnectionFiles": ['
nmfirst=1
while IFS= read -r line; do
  [ -n "$line" ] || continue
  [ $nmfirst -eq 1 ] || printf ','
  nmfirst=0
  printf '\n    %%s' "$(json_escape "$line")"
done < <(section NMCONN_LIST)
printf '\n  ],\n'

# Fstab lines array
printf '  "fstabLines": ['
first=1
while IFS= read -r line; do
  [ $first -eq 1 ] || printf ','
  first=0
  printf '\n    %%s' "$(json_escape "$line")"
done < <(section FSTAB)
printf '\n  ],\n'

# Kernels array (prefer grubby --info=ALL; fall back to /boot/vmlinuz-*)
printf '  "kernels": ['
kfirst=1
if section GRUB_INFO | grep -q '^kernel='; then
  idx=""; kpath=""; title=""
  emit_kernel() {
    [ -n "$kpath" ] || return 0
    kpath="${kpath//\"/}"
    title="${title//\"/}"
    ver=$(basename "$kpath" | sed 's/^vmlinuz-//')
    is_def=false
    [ "$kpath" = "$grub_def" ] && is_def=true
    [ $kfirst -eq 1 ] || printf ','
    kfirst=0
    printf '\n    {"index":%%s,"version":%%s,"path":%%s,"title":%%s,"default":%%s}' \
      "${idx:-0}" "$(json_escape "$ver")" "$(json_escape "$kpath")" "$(json_escape "$title")" "$is_def"
  }
  while IFS= read -r line; do
    case "$line" in
      index=*)
        emit_kernel
        idx="${line#index=}"
        kpath=""
        title=""
        ;;
      kernel=*) kpath="${line#kernel=}" ;;
      title=*) title="${line#title=}" ;;
    esac
  done < <(section GRUB_INFO)
  emit_kernel
else
  i=0
  while IFS= read -r kp; do
    [ -n "$kp" ] || continue
    ver=$(basename "$kp" | sed 's/^vmlinuz-//')
    is_def=false
    [ "$kp" = "$grub_def" ] && is_def=true
    [ $kfirst -eq 1 ] || printf ','
    kfirst=0
    printf '\n    {"index":%%d,"version":%%s,"path":%%s,"title":"","default":%%s}' \
      "$i" "$(json_escape "$ver")" "$(json_escape "$kp")" "$is_def"
    i=$((i+1))
  done < <(section VMLINUZ_LIST)
fi
printf '\n  ],\n'

# Link files array
printf '  "linkFiles": ['
lfirst=1
for f in "$WORKDIR"/links/*.link; do
  [ -f "$f" ] || continue
  base=$(basename "$f")
  content=$(cat "$f")
  [ $lfirst -eq 1 ] || printf ','
  lfirst=0
  printf '\n    {"path":%%s,"content":%%s}' "$(json_escape "/etc/systemd/network/$base")" "$(json_escape "$content")"
done
printf '\n  ]\n'
printf '}\n'
echo %s
`, shellQuote(diskPath), diskResolveSnippet(), InspectBeginMarker, InspectEndMarker)
}

// ParseInspectLogs extracts and decodes the InspectionResult JSON from pod logs.
func ParseInspectLogs(logs string) (*plan.InspectionResult, error) {
	start := strings.Index(logs, InspectBeginMarker)
	if start < 0 {
		return nil, fmt.Errorf("inspect output missing begin marker %q", InspectBeginMarker)
	}
	rest := logs[start+len(InspectBeginMarker):]
	end := strings.Index(rest, InspectEndMarker)
	if end < 0 {
		return nil, fmt.Errorf("inspect output missing end marker %q", InspectEndMarker)
	}
	payload := strings.TrimSpace(rest[:end])
	var res plan.InspectionResult
	if err := json.Unmarshal([]byte(payload), &res); err != nil {
		return nil, fmt.Errorf("parse inspection JSON: %w", err)
	}
	return &res, nil
}
