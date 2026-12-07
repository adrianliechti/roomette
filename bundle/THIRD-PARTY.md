# Third-party software

Roomette's own code is MIT ([LICENSE](../LICENSE)). This file lists what Roomette contains or builds into a host binary that is not its own, under which license, and where the source is. Every such source file says so in its header: an SPDX license identifier, and a copyright line where the original has one.

Several files are adapted from [unkernel](https://github.com/pithings/unkernel), whose own code is GPL-2.0-or-later, and from Joel Severin's [linux-wasm](https://github.com/joelseverin/linux-wasm). Roomette has modified them; the repository history records what changed and when.

## The Go host

The host's own code is MIT, the AArch64 interpreter and the x86-64 segment descriptors included.

- **Go modules** keep their own licenses: [gVisor](https://github.com/google/gvisor) (Apache-2.0), the `golang.org/x` modules (BSD-3-Clause), [compress](https://github.com/klauspost/compress) for the Zstandard of compressed disk images (BSD-3-Clause) and the rest listed in [go.mod](../go.mod).

## The kernel bundles (`roomette.wasm`, `roomette32.wasm`)

The GPL parts below are under [GPL version 2](LICENSE), or a later version where their header allows it.

- **Linux** 7.3, GPL-2.0-only with the Linux syscall exception: the stable tag from kernel.org with Roomette's [patch series](../tools/kernel/patches/linux/series). The `arch/wasm` port grew from linux-wasm and was developed further in unkernel by Pooya Parsa, Jeremy Su and contributors; each patch keeps its author. [Linux licensing rules](https://docs.kernel.org/process/license-rules.html)
- **CPU ABI and adapter** — [`kw_emu.h`](../tools/kernel/include/kw_emu.h), from unkernel, and [`cpu.c`](../tools/kernel/cpu.c), both GPL-2.0-or-later.
- **Kernel configuration** — [`roomette_defconfig`](../tools/kernel/roomette_defconfig), GPL-2.0-only, adapted from unkernel's `kw_defconfig`.
- **BusyBox** 1.38, GPL version 2: Alpine Linux's `busybox-static` package. [Alpine recipe and patches](https://gitlab.alpinelinux.org/alpine/aports/-/tree/3.25-stable/main/busybox) · [busybox.net](https://busybox.net)

The initramfs's `/init`, the scripts under `/usr/lib/kw/`, `kw-overlay` and `kwbox` ([tools/kernel/guest](../tools/kernel/guest)) are Roomette's own, under MIT.

## Build tools

These run during the kernel build and do not end up in the bundle: LLVM with Roomette's [wasm-ld patches](../tools/kernel/patches/llvm) (Apache-2.0 WITH LLVM-exception), Binaryen (Apache-2.0), and the Kbuild toolchain shim [`llvm-wrapper.py`](../tools/kernel/llvm-wrapper.py), adapted from linux-wasm (GPL-2.0-only).

[tools/syscalls](../tools/syscalls) builds and runs gVisor's system call tests (Apache-2.0) with abseil, googletest and benchmark (Apache-2.0), which it fetches when it runs: none of them is part of Roomette or of its repository.
