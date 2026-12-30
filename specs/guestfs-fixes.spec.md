# Feature Spec: Guestfs Inspect & Apply Scripts (RHEL 7/8/9)

> **Source files:** `internal/fixes/inspect.go`, `internal/fixes/apply.go`, `internal/fixes/fixes_test.go`  
> **Parent spec:** [SPEC.md](../SPEC.md)

## 1. Inspect Script Contract (`BuildInspectScript`)
Runs **read-only** via `guestfish --ro -a "$DISK" -i` and prints JSON wrapped between markers:
- Begin: `__VMFIX_INSPECT_BEGIN__`
- End: `__VMFIX_INSPECT_END__`

`ParseInspectLogs` ignores any stray libguestfs banner/warnings outside those markers.

### Hardening Rules (Learned in Production Audit & CRC Testing)
1. **Never swallow `guestfish` failures:** Do NOT append `|| true` to `guestfish --ro`. Capture stderr to `$WORKDIR/gf.err`, exit non-zero on failure, and verify at least `/etc/os-release` or `/etc/fstab` returned non-empty content.
2. **Filesystem PVC disk auto-discovery (`diskResolveSnippet`):** If `DISK=/disks/disk.img` does not exist and `/disks` is a directory, search `find /disks -maxdepth 2 -type f \( -name '*.img' -o -name '*.raw' -o -name '*.qcow2' \)`. Use it only when exactly 1 candidate exists; otherwise fail loudly with `ls -la /disks`.
3. **Fixed-appliance guestfs image requirement:** `quay.io/kubevirt/libguestfs-tools:v1.3.1` ships *without* `/usr/lib64/guestfs`, `supermin`, or `/boot/vmlinuz*` (and fails under non-root `rpm -qa`). Use either Red Hat's entitled `registry.redhat.io/container-native-virtualization/libguestfs-tools-rhel9` or build a world-readable fixed appliance via [hack/Containerfile.guestfs](../hack/Containerfile.guestfs) (`LIBGUESTFS_PATH=/opt/guestfs-appliance`, `chmod -R a+rX`, no `coreutils` conflict against Stream 9's `coreutils-single`).

### Fields Collected
- `/etc/os-release` → `osRelease`, `osVersionId`, `osMajorVersion`, `osPrettyName`
- `/etc/selinux/config` → `selinuxMode`
- `/etc/fstab` → `fstabLines[]`
- `/etc/systemd/network/*.link` → `linkFiles[]` (exact content read via `virt-cat --ro`)
- `/etc/sysconfig/network-scripts/ifcfg-*` (excluding `ifcfg-lo`) → `ifcfgFiles[]`
- `/etc/NetworkManager/system-connections/*.nmconnection` → `nmConnectionFiles[]`
- Derived `networkConfigStyle`: `ifcfg` | `nmconnection` | `mixed` | `unknown`
- `/etc/udev/rules.d/70-persistent-net.rules` existence → `hasPersistentNetRules`
- GRUB config probe (`/boot/efi/EFI/redhat/grub.cfg`, `/boot/efi/EFI/*/grub.cfg`, `/boot/grub2/grub.cfg`) → `grubConfigPath`
- `/boot/loader/entries/*.conf` existence → `usesBLS`
- `grubby --default-kernel`, `grubby --info=ALL` (fallback: `/boot/vmlinuz-*` excluding `rescue`) → `defaultKernel`, `kernels[]`
- `rpm -q qemu-guest-agent` / `dpkg -s qemu-guest-agent` → `qgaInstalled`
- systemd wants symlinks → `qgaEnabled`
- `command -v nmcli` → `networkManagerInstalled`

## 2. RHEL 7 / 8 / 9 Decision Matrix

| Concern | RHEL 7 | RHEL 8 | RHEL 9 |
| --- | --- | --- | --- |
| Primary NIC rename | `/etc/systemd/network/10-v2v-<iface>.link` | Same | Same |
| Legacy udev rule | Comments matching MAC in `70-persistent-net.rules` (backup once) | Checked & handled if present | Checked & handled if present |
| Profile sync (`syncProfiles=true`) | Updates `ifcfg-*` matching `HWADDR=<mac>` (`DEVICE`, `NAME`, `ONBOOT=yes`, backup once) | Syncs `ifcfg-*` and/or `.nmconnection` | Updates `.nmconnection` matching `mac-address=<mac>` (`interface-name`, `chmod 600`, backup once) |
| First-boot activation | `nmcli conn reload && nmcli conn up <iface> \|\| nmcli dev connect <iface>` | Same | Same |
| Bootloader style | Non-BLS (`grub.cfg`) | BLS (`/boot/loader/entries/*.conf`) | BLS (`/boot/loader/entries/*.conf`) |
| Default kernel switch | `grubby --set-default`, fallback `grub2-set-default` on UEFI + BIOS `grub.cfg` | `grubby --set-default` (updates BLS/`grubenv`) | `grubby --set-default` (updates BLS/`grubenv`) |
| Initramfs check | `lsinitrd` checks `virtio_blk`; rebuilds via `dracut -f --add-drivers ...` if absent | Same | Same |
| QGA package install | `yum install -y qemu-guest-agent` (or `offline-rpm`) | `dnf install -y qemu-guest-agent` (or `offline-rpm`) | `dnf install -y qemu-guest-agent` (or `offline-rpm`) |

## 3. Apply Script Pseudocode (`BuildApplyScript`)

```text
set -euo pipefail
export LIBGUESTFS_BACKEND=direct
DISK = shellQuote(diskPath)
WORKDIR = mktemp -d
trap cleanup WORKDIR

vcArgs = ["-a", "\"$DISK\""]

IF rootPassword.enabled:
    verify secret file exists
    tr -d '\r\n' < secretPWPath > "$WORKDIR/rootpw" && chmod 600 "$WORKDIR/rootpw"
    verify "$WORKDIR/rootpw" is non-empty
    vcArgs += ["--root-password", "file:\"$WORKDIR/rootpw\""]
    IF expireOnFirstLogin:
        vcArgs += ["--run-command", "'chage -d 0 root'"]

IF network.enabled:
    write "$WORKDIR/net.link" with lowercased MACAddress + Name
    vcArgs += ["--mkdir", "/etc/systemd/network", "--upload", "$WORKDIR/net.link:/etc/systemd/network/10-v2v-<iface>.link"]
    IF network.syncProfiles:
        vcArgs += ["--run-command", buildNetworkProfileSyncCommand(iface, lower(mac))]

IF fstab.action != "none":
    virt-cat --ro -a "$DISK" /etc/fstab > "$WORKDIR/fstab.orig"
    transform via awk:
      - nofail-nonroot: append ",nofail" to non-critical, non-swap entries lacking nofail
      - custom: comment (#vmfix# ), nofail, replace, add (deduplicated via grep -qxF)
    vcArgs += ["--run-command", "'test -f /etc/fstab.vmfix.bak || cp -p /etc/fstab /etc/fstab.vmfix.bak'"]
    vcArgs += ["--upload", "$WORKDIR/fstab.new:/etc/fstab"]

IF kernel.enabled:
    buildKernelCommand:
      1. verify /boot/vmlinuz-<target> exists
      2. grubby --set-default OR grub2-set-default scanning UEFI + BIOS grub.cfg
      3. IF rebuildInitramfs: lsinitrd check for virtio_blk -> dracut -f --add-drivers ...

IF guestAgent.enabled:
    IF mode == "firstboot":
        inject vmfix-firstboot.sh + vmfix-firstboot.service:
          - After=NetworkManager.service (NOT network-online.target — avoid chicken-and-egg!)
          - run nmcli conn reload && nmcli conn up <iface> || nmcli dev connect <iface>
          - 3-attempt retry loop (10s sleep) for dnf / yum / apt-get install qemu-guest-agent
          - enable --now qemu-guest-agent, then self-disable & remove unit + script
    ELSE IF mode == "offline-rpm":
        verify via `find /qga-rpms -type f -name '*.rpm'` (supports subdirectories)
        --copy-in /qga-rpms:/tmp/vmfix-qga-rpms
        RPMS=$(find /tmp/vmfix-qga-rpms -type f -name '*.rpm'); rpm -Uvh --replacepkgs $RPMS; systemctl enable qemu-guest-agent || true; rm -rf /tmp/vmfix-qga-rpms
ELSE IF network.enabled AND network.activateOnBoot:
    inject net-only self-cleaning vmfix-firstboot.service

IF selinuxRelabel:
    vcArgs += ["--selinux-relabel"]

exec virt-customize <vcArgs...>
```

## 4. Acceptance Criteria
- Every generated inspect and apply script passes `bash -n`.
- Inspect script fails loudly if `guestfish --ro` fails or mounts neither `/etc/os-release` nor `/etc/fstab`.
- `rootpw` Secret file is stripped of `\r\n` into `$WORKDIR/rootpw` (`chmod 600`) before `virt-customize`.
- `vmfix-firstboot.service` uses `After=NetworkManager.service` (not `network-online.target`) and retries package install up to 3 times.
- `offline-rpm` discovers RPMs recursively with `find`.
- `/etc/fstab.vmfix.bak` is never overwritten if it already exists.
- `fstab` `add` edits never append duplicate identical lines.
- `.nmconnection` files remain `chmod 600` after edit.
- All user-supplied values in shell commands are passed through `shellQuote`.
