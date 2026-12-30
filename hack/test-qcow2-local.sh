#!/usr/bin/env bash
set -euo pipefail

# Lightweight local test harness: runs a real generated virt-customize pass
# against a throwaway QCOW2 overlay image (never modifies your base image).
#
# Prerequisites:
#   sudo apt install libguestfs-tools qemu-utils
#
# Usage:
#   ./hack/test-qcow2-local.sh /path/to/rhel9-or-centos9.qcow2

if [[ $# -lt 1 ]]; then
  echo "Usage: $0 <path-to-base-qcow2-image>" >&2
  exit 1
fi

BASE_IMG="$1"
if [[ ! -f "$BASE_IMG" ]]; then
  echo "ERROR: Base image not found: $BASE_IMG" >&2
  exit 1
fi

for tool in qemu-img guestfish virt-customize virt-cat; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "ERROR: Required tool '$tool' not found. Install with: sudo apt install libguestfs-tools qemu-utils" >&2
    exit 1
  fi
done

WORKDIR="$(mktemp -d /tmp/vmfix-qcow2-test.XXXXXX)"
trap 'rm -rf "$WORKDIR"' EXIT

OVERLAY="$WORKDIR/test-disk.qcow2"
PWFILE="$WORKDIR/rootpw"
printf 'TempTestPass123!\n' > "$PWFILE"

echo "[1/5] Creating QCOW2 overlay from $BASE_IMG..."
qemu-img create -f qcow2 -b "$(realpath "$BASE_IMG")" -F qcow2 "$OVERLAY" >/dev/null

export LIBGUESTFS_BACKEND=direct

TEST_IFACE="ens192"
TEST_MAC="52:54:00:de:ad:be"
LINK_FILE="$WORKDIR/10-v2v-${TEST_IFACE}.link"
cat > "$LINK_FILE" <<EOF
[Match]
MACAddress=${TEST_MAC}

[Link]
Name=${TEST_IFACE}
EOF

echo "[2/5] Running pass 1 (root pw, .link, fstab backup+add, SELinux relabel)..."
tr -d '\r\n' < "$PWFILE" > "$WORKDIR/rootpw.trimmed"
chmod 600 "$WORKDIR/rootpw.trimmed"

virt-cat --ro -a "$OVERLAY" /etc/fstab > "$WORKDIR/fstab.orig"
cp "$WORKDIR/fstab.orig" "$WORKDIR/fstab.new"
TEST_FSTAB_LINE="UUID=00000000-0000-0000-0000-000000000001 /mnt/vmfix-test xfs defaults,nofail 0 0"
grep -qxF -- "$TEST_FSTAB_LINE" "$WORKDIR/fstab.new" || printf '%s\n' "$TEST_FSTAB_LINE" >> "$WORKDIR/fstab.new"

virt-customize -a "$OVERLAY" \
  --root-password file:"$WORKDIR/rootpw.trimmed" \
  --mkdir /etc/systemd/network \
  --upload "$LINK_FILE:/etc/systemd/network/10-v2v-${TEST_IFACE}.link" \
  --run-command 'test -f /etc/fstab.vmfix.bak || cp -p /etc/fstab /etc/fstab.vmfix.bak' \
  --upload "$WORKDIR/fstab.new:/etc/fstab" \
  --selinux-relabel

echo "[3/5] Running pass 2 (idempotency check)..."
BACKUP_BEFORE="$(guestfish --ro -a "$OVERLAY" -i cat /etc/fstab.vmfix.bak)"
virt-cat --ro -a "$OVERLAY" /etc/fstab > "$WORKDIR/fstab.pass2"
grep -qxF -- "$TEST_FSTAB_LINE" "$WORKDIR/fstab.pass2" || printf '%s\n' "$TEST_FSTAB_LINE" >> "$WORKDIR/fstab.pass2"

virt-customize -a "$OVERLAY" \
  --mkdir /etc/systemd/network \
  --upload "$LINK_FILE:/etc/systemd/network/10-v2v-${TEST_IFACE}.link" \
  --run-command 'test -f /etc/fstab.vmfix.bak || cp -p /etc/fstab /etc/fstab.vmfix.bak' \
  --upload "$WORKDIR/fstab.pass2:/etc/fstab"

echo "[4/5] Verifying guest state..."
LINK_OUT="$(virt-cat --ro -a "$OVERLAY" "/etc/systemd/network/10-v2v-${TEST_IFACE}.link")"
echo "$LINK_OUT" | grep -q "MACAddress=${TEST_MAC}"
echo "$LINK_OUT" | grep -q "Name=${TEST_IFACE}"

FSTAB_COUNT="$(virt-cat --ro -a "$OVERLAY" /etc/fstab | grep -cxF -- "$TEST_FSTAB_LINE")"
if [[ "$FSTAB_COUNT" -ne 1 ]]; then
  echo "FAIL: expected exactly 1 test fstab line after 2 runs, got $FSTAB_COUNT" >&2
  exit 1
fi

BACKUP_AFTER="$(guestfish --ro -a "$OVERLAY" -i cat /etc/fstab.vmfix.bak)"
if [[ "$BACKUP_BEFORE" != "$BACKUP_AFTER" ]]; then
  echo "FAIL: /etc/fstab.vmfix.bak changed on pass 2!" >&2
  exit 1
fi

echo "[5/5] PASS: overlay verified (base image untouched)."
echo "  - /etc/systemd/network/10-v2v-${TEST_IFACE}.link matches ${TEST_MAC} -> ${TEST_IFACE}"
echo "  - /etc/fstab test entry count = ${FSTAB_COUNT} (idempotent)"
echo "  - /etc/fstab.vmfix.bak preserved unchanged across pass 2"
