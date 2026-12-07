# Building Roomette's Linux kernel

`task roomette:build` builds `bundle/roomette.wasm` and `bundle/roomette32.wasm` using Docker BuildKit. Both are the same kernel sources and [configuration](roomette_defconfig), built twice. The first is for the Go host: it has [several CPUs](smp.config) (`CONFIG_SMP`, at most 16), so its memory is shared between one instance of the module per CPU and its code has atomic instructions, and it keeps its 64-bit addresses, with which the Go host gives it up to 128 GiB of memory, the most its module declares ([`llvm-wrapper.py`](llvm-wrapper.py)). The second is for the browser: for one CPU, and with the addresses lowered to 32 bits, since a WebAssembly engine checks every access to a memory with 64-bit addresses; it reaches 4 GiB. The build context is this directory. It contains the kernel port, boot sources and recipes. The existing Wasm, the Debian example disk and a separate unkernel checkout are outside that context.

| Input | Where Roomette maintains it |
| --- | --- |
| Linux stable 7.3.8, based on `5c986616994475d0e5f56f22dfddd2fadcd2c07b` | The [Dockerfile](Dockerfile) fetches the pristine commit from kernel.org. [The Linux patch series](patches/linux/series) adds the Wasm architecture port, scheduling and memory changes, and guest devices. [roomette_defconfig](roomette_defconfig) selects the drivers. |
| LLVM 23.1.8 | The [three linker patches](patches/llvm) provide the linker-script features used by Linux. Clang targets Wasm for the kernel, AArch64 for the boot utility, and AArch64 and x86-64 ELF for the vDSOs. Binaryen 134 optimizes the kernel and, for `roomette32.wasm`, lowers its memory and table indices to 32 bits. Binaryen 133 removed every `atomic.fence` at `-O1` and above, which are the full barriers of the kernel for several CPUs (`smp_mb()`, and the acquire and release accesses built on it): a CPU's store could then pass its later load, and a task that waited missed its wakeup. [verify.mjs](verify.mjs) checks that the barriers are there. |
| Guest CPU | [The ABI header](include/kw_emu.h) defines the kernel register and event frames. [The C adapter](cpu.c) calls the Go host. Linux Kbuild names the archive input `KWEMU`. Roomette links `libcpu.a` there. |
| Boot filesystem and writable disk | [The initramfs recipe](guest/initramfs.sh) installs BusyBox, the ARM64 `kwbox` utility, and [the boot scripts](guest/base). [The disk recipe](datadisk.sh) creates a checked, reproducible ext4 template. [The bundle writer](bundle.mjs) appends both to the linked Wasm. |

The Dockerfile and [download script](fetch-tools.sh) contain the source revisions and target package digests. The compilation, linking, filesystem creation and packaging stages run with `--network=none`. The graphics driver group is disabled because Roomette's devices are virtio devices: a console, disks, Ethernet, a balloon, an entropy source, sockets to the host and the host's directories. The ARM64 boot utility, `kwbox`, uses no C library: clang and ld.lld build it alone.

## Updating Linux

Change `LINUX_REV` to the desired commit in the upstream stable series. The build applies the patches in `series` order with `git am` to a fresh checkout, then checks the requested Kconfig options and CPU frame layout. When a stable change overlaps a patch, refresh that patch against the new tree and retain its author and source notices.

To force a fresh compile while reusing verified tool and source downloads, run this from the Roomette repository root.

```sh
docker buildx build --no-cache-filter linker,kernel,boot,disk,bundle \
  --output type=local,dest=./out tools/kernel
```

Run `go test -count=1 ./...` against the embedded result. For application checks, set [Timmy](https://github.com/adrianliechti/timmy)'s `ROOMETTE_KERNEL` to the absolute path to the freshly built `roomette.wasm`. `ROOMETTE_FILL_MEMORY=1 go test -run TestGuestMemoryAbove4GiB .` fills 5 GiB of a 6 GiB guest, which takes that much host memory. The release checks cover guest boot, disk reads and writes, networking, PostgreSQL accepting connections, and single-node Elasticsearch returning green cluster health on arm64 and amd64 hosts.

## Port history

The original Roomette build used the unkernel Linux port at `df6d726178d9f37b141a8f3af5f355cc36590f67`. The first independent rebuild reproduced its Linux 7.3.4 bundle with identical boot files, disk template and kernel code. Only the kernel build user and host strings changed. That baseline had 33 Linux patches. The initial ARM64-only 7.3.7 build carried 25 Linux patches and maintains its configuration separately. It drops six DRM patches, the framebuffer driver and the virtio display transport. A new patch emits built-in module metadata as a Wasm custom section so Linux can extract its module inventory. [Imported sources](https://github.com/pithings/unkernel/tree/df6d726178d9f37b141a8f3af5f355cc36590f67/kernel)

The mixed-architecture build adds four Linux patches and the x86 CPU frame from Jeremy Su and Pooya Parsa’s draft at revision `dba6d8134919ee087aff92a3eb046e3345720f21`. Roomette added a fifth patch to export the x86-64 vDSO's stub at `LINUX_2.6` for glibc and Go; a vDSO of its own for both ISAs, which reads the clock without a system call, has replaced it. The CPU adapter links to Roomette’s Go imports for both architectures. [Pinned upstream revision](https://github.com/pithings/unkernel/tree/dba6d8134919ee087aff92a3eb046e3345720f21) · [Upstream PR](https://github.com/pithings/unkernel/pull/100)

Two later unkernel patches follow. One limits FUSE directory reads to one page under `VMALLOC_FLAT`, which cannot map scattered pages ([`bba44ebc06bb803ec45043515c07b84eede027ea`](https://github.com/pithings/unkernel/commit/bba44ebc06bb803ec45043515c07b84eede027ea)). A buffer of pages that follow each other, which a Roomette patch had in its place for a while, listed a share's directories no faster, and the patch was four times as long. The other adds `DUMMY_NUMDUMMIES`, which Roomette sets to 0 so that no `dummy0` appears at boot ([`a7daa0443d7e3a559ec2103a2da3e617addc53c5`](https://github.com/pithings/unkernel/commit/a7daa0443d7e3a559ec2103a2da3e617addc53c5)). A Roomette patch exports only the five symbols that the hosts read instead of every symbol, so that wasm-opt removes the functions that nothing calls. The kernel for several CPUs exports three more: `kw_secondary_entry`, where a CPU after the first begins, `__wasm_init_memory_flag`, which says that the shared memory has its data, and `kw_irq_word`, which each instance has for the address of its CPU's pending interrupts. [verify.mjs](verify.mjs) checks both lists.

Two Roomette patches make user memory cheaper for the host to keep track of. The port flushed the host's translations of a page after each page fault that mapped the page or widened its access. The host keeps a translation only of a walk that found what the access needs, so such a flush never found anything to drop, and the first patch leaves it out, which saves a call to the host for each page fault. The second lets the host keep the translations of the seven address spaces that a CPU ran before the one that runs, as a processor with address-space IDs does. Each flush of an mm advances the mm's generation, and on a switch the CPU has the host take an mm's translations back only if the mm's generation is still the one that the CPU left it at (`kw_switch_pgd()`). A host that keeps one address space's translations and drops them when the page table changes, as the browser's does, sees no difference.

The devices are virtio-mmio devices (virtio 1.2, 4.2), the console among them, which the stock virtio-mmio driver serves and Linux has drivers for. A machine reaches such a device's registers through memory that traps, which a WebAssembly memory does not have; the port has the kernel's accessors of I/O memory (`readl()`, `writel()` and the rest, in `asm/io.h`) call the host instead for an address from `WASM_MMIO_BASE` (1 TiB) on, above any guest's memory: `wasm_mmio_read(addr, size)` and `wasm_mmio_write(addr, size, value)`. Every other address is memory, as before. The host has its devices there one after the other, in windows of 512 bytes, and the port registers a platform device for each window that answers with virtio-mmio's magic value, at most 32 ([`virtio.c`](patches/linux/wasm-the-host-s-devices-are-virtio-mmio-devices.patch)). The queues are split virtqueues that the host reads and fills in the guest's memory. The kernel has the stock drivers of the seven devices that the Go host has:

| Driver | Device of the host | What the guest has |
| --- | --- | --- |
| virtio-console (`CONFIG_VIRTIO_CONSOLE`) | [`console.go`](../../console.go) | `hvc0`, the console: what the guest writes goes to `Config.Console`, and `Config.ConsoleInput` is what it reads. In the browser, the page's terminal. Input waits until the guest runs its first program: the driver drops what comes before its port is set up, and a device with one port is not told when that is. |
| virtio-blk (`CONFIG_VIRTIO_BLK`) | [`blk.go`](../../blk.go) | `/dev/vda`, `/dev/vdb`, …, with a queue for each CPU, flush, discard and write-zeroes |
| virtio-net (`CONFIG_VIRTIO_NET`) | [`net.go`](../../net.go) | `eth0`, with checksums and TCP segmentation left to the host in both directions |
| virtio-balloon (`CONFIG_VIRTIO_BALLOON`, `CONFIG_PAGE_REPORTING`) | [`balloon.go`](../../balloon.go) | free page reporting: memory that the guest frees goes back to the host; and the balloon, which the host inflates when its own memory runs short, deflated on OOM |
| virtio-rng (`CONFIG_HW_RANDOM_VIRTIO`) | [`rng.go`](../../rng.go) | `/dev/hwrng`, and entropy for the kernel's random number generator, from the host's |
| virtio-vsock (`CONFIG_VIRTIO_VSOCKETS`) | [`vsock`](../../vsock) | `AF_VSOCK` streams to the host |
| virtio-fs (`CONFIG_VIRTIO_FS`) | [`virtiofs`](../../virtiofs) | `mount -t virtiofs` of the host's directories |

Every CPU reads and writes the registers itself, and the Go host answers on every CPU: it raises the devices' shared interrupt (`WASM_IRQ_VIRTIO`) on the CPU whose notification it answered, so that a request ends on the CPU that made it, and on the CPU that a device last heard from for what it does by itself. For that the interrupt takes the edge flow (`handle_edge_irq()`), with which a CPU that finds another one in the handler leaves the interrupt pending for it instead of dropping it. The devices' DMA mask is 64 bits, for guests above 4 GiB.

The series has 28 patches. It lost thirteen to stock Linux in two steps, and seven more in a third, in which three of Roomette's own came; a fourth made the console virtio's, and a fifth the transport virtio-mmio. Two give arm64 tasks SVE and x86-64 tasks the state of AVX-512, one every task a vDSO, one maps a program's data without execute permission, and the last three give x86-64 programs what Linux on x86-64 does for ptrace, `semctl`, `clone`, the vsyscall page, `openat2` and `/proc/PID/fdinfo`.

Seven went with the first virtio devices, and the configuration the options that they were for. The drivers `kwvsock` (sockets through imports of its own, which virtio-vsock replaces), `kwshm`, `kwinput` with its `sysrq` change, and `kwsnd` had no device in either host, which answered their probes with `-ENODEV`. 9p, with the `metatimeout` patch, was how a guest mounted a directory of the host over TCP before virtio-fs. `NET_DEVMEM` needs a DMA buffer, which nothing selects without DRM, so the patch that let it be turned off changed nothing. The input layer, ALSA and the network file systems menu are off.

Six went with the disks and the network:

- `kwblk`, upstream's block driver, and the Roomette patch that let every CPU submit to it (`KWBLK_F_ANY_CPU`): virtio-blk has a queue for each CPU. On one CPU it is as fast, and on four a small direct read or write takes half the time.
- `kwnet`, upstream's Ethernet driver, which copied every frame through imports on CPU 0: virtio-net sends from the CPU that has the packet, into buffers of the guest that the host reads and fills in place.
- `DUMMY_NUMDUMMIES` and `NF_CONNTRACK_HASHSIZE`, two options that set at build time what Linux takes as boot parameters: `dummy.numdummies=0` and `nf_conntrack.hashsize=1024` are in the command line that the bundle carries (`roomette.cmdline`, [bundle.mjs](bundle.mjs)), with `virtio_net.napi_tx=0`.
- A change to `map_anon_folio_pte_nopf()` that saved an atomic addition of zero for each anonymous page fault, which no measurement here shows.

[verify.mjs](verify.mjs) checks that the kernel imports the two functions of the devices' registers and none of the removed drivers'. The patches are in the history of this directory and apply to the same tree, should a host get such a device.

The third step took out what neither of Roomette's hosts uses, and what the build or a host can do in the kernel's place:

- Snapshots of a running guest, the profiler and the `sync` that a host asks for (`park.c`, `prof.c`, `sync.c`) left the port, and with the snapshots three patches outside it: park points for every kernel thread, `drop_caches()` for callers in the kernel, and a reseed of the random numbers. The port is no longer upstream's there.
- The hook in `panic()` became a panic notifier that the port registers, the last of the chain: it flushes the console and ends the machine with the message.
- erofs lost its compression (`EROFS_FS_ZIP`), and with it the patch that made the decompressors work without `vmap`. A read-only root image reaches the guest as it is. A host keeps it compressed and decompresses the parts that the guest reads ([`zdisk`](../../zdisk)), in native code and outside the guest's memory.
- The patch that listed the module's exports in the port's Makefile is the list in [`llvm-wrapper.py`](llvm-wrapper.py) now. The kernel's linker script needs `__start_init_stack`, which `wasm-ld` defines only if an object refers to it: [`cpu.c`](cpu.c) does.

The fourth step made the console a virtio device. The port's console driver, `hvc_wasm`, wrote through WASI's standard output, read standard input, which the idle loop polled, and had an interrupt and a window size of its own. The stock virtio-console driver is `hvc0` now, input and window size included, and the port keeps a boot console on standard output for the messages before it registers. Normally that changes nothing: the kernel keeps its messages until a console prints them, and a panic's message reaches the host anyway. The boot console shows what a kernel said before it failed early, and a WASI host without virtio-console keeps it, with output and no input. The browser's worker has the console device in JavaScript.

The fifth step replaced the port's virtio transport with the stock one. `kwvirtio`, from unkernel at [`7bd38d8854f9e66c1c3c529c9afa37b138e3f038`](https://github.com/pithings/unkernel/tree/7bd38d8854f9e66c1c3c529c9afa37b138e3f038/kernel/patches/linux), was a driver in `drivers/virtio` with nine imports of its own, one for each thing that a driver does with a device, and a Roomette patch let every CPU call it. In its place the port's accessors of I/O memory call the host for the addresses of the devices' registers, and the stock virtio-mmio driver does the rest: 117 lines in `arch/wasm` instead of 465 in `drivers/virtio` and 50 more for every CPU. A device does the same for both: the two hosts answer registers instead of calls, and the browser's worker has them in JavaScript. With virtio-mmio the kernel calls the host twice for each device at an interrupt instead of once, as the driver reads the interrupt's status and then acknowledges it: 4% more time for a small direct write to a disk on one CPU, and no difference for the network or large requests.

The build moved to LLVM 23.1.6, then the newest release (now 23.1.8), with the three linker patches ported to it. Clang 23 refuses a static declaration of a function that has an external one, which the port's hook for the return to user mode was (`arch_exit_to_user_mode_schedule()`): a patch defines it as the other architectures do. LLVM 23 does not make the build's other patches unnecessary. Its Wasm assembler still refuses the `"a"` section flag and `.previous` (`wasm: allow building with stock LLVM`), Kbuild still runs `modpost` on `vmlinux.o` in every build and expects ELF (`mk_elfconfig`), and `objcopy` still finds no `.modinfo` in a Wasm module but a custom section (`wasm: emit built-in module information as a custom section`).

Every patch, what it is for and what could take its place is in [the patches' README](patches/linux/README.md), with what the port consists of.

`kwbox` gained the guest's end of the sockets for programs that open files and TCP connections only: `kwbox vsock open` runs a program with descriptors that are streams to the host, `kwbox vsock listen` runs a program for each stream that the host opens, and `kwbox vsock forward` passes streams on to TCP ports of the guest's loopback.

## What runs in the guest

The initramfs has BusyBox, `/init` and the base shell. The boot layer, which `/init` lays over a distro image as the upper of two read-only layers, has the scripts below and `kwbox`.

| File | What it does | What for | What could take its place |
| --- | --- | --- | --- |
| [`/init`](guest/base/initramfs/init) | Finds the disks labelled `kwroot` and `kwdata`, lays an overlay over the image whose changes live on the data disk, and starts the distro's init; safe mode and `kw.root=`. | A distro image with changes that last. | An embedder's own `/init`: mola and timmy bring their PID 1 already, and Roomette would have the base shell alone. |
| [`kwbox`](guest/src) (C without a C library) | `growfs`; `vsock open`, `listen` and `forward`; a stand-in for `tty`. | The streams of mola and timmy; a data disk that grew. | In a distro image, `socat` or systemd's socket units for the streams and `resize2fs` for the disk. In the initramfs there is nothing else. |
| [`/usr/lib/kw/rc`](guest/base/rootfs/usr/lib/kw/rc) | Mounts cgroup2, devpts and shm, sets the host name, brings up `lo`, and gives `eth0` the addresses, routes and name server of the kernel's command line (`ip=`, IPv4's in the kernel's form and IPv6's in dracut's), and adds the host's certificate authorities (`Config.Certificates`) to the distribution's trust store where they changed. | Images whose init does none of it. | An init such as systemd for the mounts. For the network: systemd's network generator, which reads both `ip=`; `CONFIG_IP_PNP`, with which the kernel reads IPv4's itself, 40 ms slower at each start (it sleeps through four ticks for a link that is up); or DHCP for IPv4, which the host still answers, with a client and its script in the guest. |
| [`/usr/lib/kw/shutdown`](guest/base/rootfs/usr/lib/kw/shutdown) | Ends every process and leaves `/data` clean. | A data disk that needs no recovery after a poweroff. | A distro's own shutdown. |
| [`/usr/lib/kw/welcome`](guest/base/rootfs/usr/lib/kw/welcome), [`kw-overlay`](guest/base/rootfs/usr/sbin/kw-overlay) | What a user should read after a start; a look at the overlay's changes, and a way to set them aside. | Convenience. | The embedders. |
| [`kw/lib/sysinit`](guest/base/initramfs/kw/lib/sysinit), `etc/inittab`, `etc/profile` | The base shell, when there is no distro. | Examples and tests. | Nothing. |

## What the build consists of

| File | What it does | What could take its place |
| --- | --- | --- |
| [`Dockerfile`](Dockerfile), [`build.sh`](build.sh), [`linux.sh`](linux.sh) | The build of both kernels, pinned and without a network; applies the series. | Nothing. |
| [`patches/llvm`](patches/llvm), [`llvm-wrapper.py`](llvm-wrapper.py) | Linker scripts in the Wasm linker; Kbuild's calls of the tools made to fit; the kernel's exports. | The linker patches upstream. |
| [`fetch-tools.sh`](fetch-tools.sh) | Binaryen and BusyBox, by their checksums. | Nothing. |
| [`cpu.c`](cpu.c), [`include/kw_emu.h`](include/kw_emu.h) | What the kernel and the Go host agree on about a guest CPU, with checks of the layout. | Nothing. |
| [`guest/initramfs.sh`](guest/initramfs.sh), [`guest/mkcpio.py`](guest/mkcpio.py), [`guest/programs.sh`](guest/programs.sh) | The initramfs and `kwbox`, the same at every build. | Nothing. |
| [`datadisk.sh`](datadisk.sh), [`mke2fs.conf`](mke2fs.conf), [`sparse.mjs`](sparse.mjs) | The template of an empty ext4 data disk. | `mke2fs` in the guest at the first start, which the initramfs would have to carry. |
| [`bundle.mjs`](bundle.mjs), [`memory.mjs`](memory.mjs), [`verify.mjs`](verify.mjs) | Appends the initramfs, the command line and the disk template to the kernel; checks its imports and exports. | Nothing. |
| [`roomette_defconfig`](roomette_defconfig), [`smp.config`](smp.config) | The configuration. | Nothing. |
