#!/usr/bin/env bash
# Build the initramfs, /build/base.cpio: BusyBox, /init and the base shell
# (base/initramfs), and the boot layer at /kw/layer (base/rootfs and kwbox)
# that /init lays over a distro image.
set -euo pipefail
umask 022
out=/build/initramfs
root=$out/root
layer=$root/kw/layer
mkdir -p "$root"/{bin,dev,proc,sys,run,tmp,data,mnt,root,etc,kw/distro,kw/tmp,usr/bin,usr/sbin,usr/lib}
mkdir -p "$layer"/{data,usr/bin,usr/sbin,usr/local/sbin,usr/lib}
chmod 1777 "$root/tmp"
chmod 700 "$root/root"

# BusyBox, with a link for each applet. The applet names are a sorted table
# of strings in the binary, starting with "[" and "[[".
install -m 755 /opt/guest/busybox.static "$root/bin/busybox"
python3 -I - "$root/bin/busybox" > "$out/applets" <<'PY'
import re, sys
data = open(sys.argv[1], "rb").read()
start = data.find(b"\0[\0[[\0")
if start < 0 or data.find(b"\0[\0[[\0", start + 1) >= 0:
    sys.exit("busybox: cannot find its table of applet names")
names = []
for name in data[start + 1:].split(b"\0"):
    if not re.fullmatch(rb"[][a-z0-9_.-]+", name):
        break
    names.append(name.decode())
if names != sorted(names):
    sys.exit("busybox: the applet names are not sorted")
print("\n".join(names))
PY
# The applets that the scripts use.
for a in sh awk basename cat chmod chown chroot cp cut date dd du grep hostname init ip kill ln md5sum \
	mkdir mount mountpoint mv pivot_root printf readlink rm sed sleep stat sync sysctl tr umount; do
	grep -qx "$a" "$out/applets" || { echo "initramfs: busybox has no $a applet" >&2; exit 1; }
done
while read -r a; do ln -s busybox "$root/bin/$a"; done < "$out/applets"

cp -R guest/base/initramfs/. "$root/"
cp -R guest/base/rootfs/. "$layer/"
printf '%s\n' 'root:x:0:0:root:/root:/bin/sh' > "$root/etc/passwd"
printf '%s\n' 'root:x:0:' 'tty:x:5:' > "$root/etc/group"
echo hvc0 > "$root/etc/securetty"
bash guest/programs.sh
install -m 755 programs/kwbox "$layer/usr/bin/kwbox"
# The base shell finds the layer's tools at their usual places too.
ln -s /kw/layer/usr/bin/kwbox "$root/usr/bin/kwbox"
ln -s /kw/layer/usr/lib/kw "$root/usr/lib/kw"
ln -s /kw/layer/usr/sbin/kw-overlay "$root/usr/sbin/kw-overlay"

# The base's id: a hash of the tree (names, modes, links and contents).
id=$(tar -C "$root" --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner -cf - . | sha256sum | cut -c1-16)
echo "base-$id" > "$layer/usr/lib/kw-base"
echo "base id: base-$id"
python3 -I guest/mkcpio.py "$root" /build/base.cpio dev/console:c:5:1:600 dev/null:c:1:3:666
