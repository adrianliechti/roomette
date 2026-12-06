# Building Roomette's Linux kernel

`task roomette:build` builds `bundle/roomette.wasm` and `bundle/roomette32.wasm` using Docker BuildKit. Both are the same kernel sources and [configuration](roomette_defconfig), built twice. The first is for the Go host: it has [several CPUs](smp.config) (`CONFIG_SMP`, at most 16), so its memory is shared between one instance of the module per CPU and its code has atomic instructions, and it keeps its 64-bit addresses, with which the Go host gives it up to 128 GiB of memory, the most its module declares ([`llvm-wrapper.py`](llvm-wrapper.py)). The second is for the browser: for one CPU, and with the addresses lowered to 32 bits, since a WebAssembly engine checks every access to a memory with 64-bit addresses; it reaches 4 GiB. The build context is this directory. It contains the kernel port, boot sources and recipes. The existing Wasm, the Debian example disk and a separate unkernel checkout are outside that context.

| Input | Where Roomette maintains it |
| --- | --- |
| Linux stable 7.3.7, based on `c75c928bb4af01748aa107d9fb254e7ac79c49a9` | The [Dockerfile](Dockerfile) fetches the pristine commit from kernel.org. [The Linux patch series](patches/linux/series) adds the Wasm architecture port, scheduling and memory changes, and guest devices. [roomette_defconfig](roomette_defconfig) selects the drivers. |
| LLVM 22.1.8 | The [three linker patches](patches/llvm) provide the linker-script features used by Linux. Clang targets Wasm for the kernel and AArch64 for the boot utility. Binaryen 133 optimizes the kernel and, for `roomette32.wasm`, lowers its memory and table indices to 32 bits. |
| Guest CPU | [The ABI header](include/kw_emu.h) defines the kernel register and event frames. [The C adapter](cpu.c) calls the Go host. Linux Kbuild names the archive input `KWEMU`. Roomette links `libcpu.a` there. |
| Boot filesystem and writable disk | [The initramfs recipe](guest/initramfs.sh) installs BusyBox, the ARM64 `kwbox` utility, and [the boot scripts](guest/base). [The disk recipe](datadisk.sh) creates a checked, reproducible ext4 template. [The bundle writer](bundle.mjs) appends both to the linked Wasm. |

The Dockerfile and [download script](fetch-tools.sh) contain the source revisions and target package digests. The compilation, linking, filesystem creation and packaging stages run with `--network=none`. The graphics driver group is disabled because Roomette exposes a serial console and virtio devices: disks, Ethernet, a balloon, sockets to the host and the host's directories. The ARM64 boot utility, `kwbox`, uses no C library: clang and ld.lld build it alone.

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

The mixed-architecture build adds four Linux patches and the x86 CPU frame from Jeremy Su and Pooya Parsa’s draft at revision `dba6d8134919ee087aff92a3eb046e3345720f21`. Roomette adds a fifth patch to export the x86-64 vDSO symbols at `LINUX_2.6` for glibc and Go. The CPU adapter links to Roomette’s Go imports for both architectures. [Pinned upstream revision](https://github.com/pithings/unkernel/tree/dba6d8134919ee087aff92a3eb046e3345720f21) · [Upstream PR](https://github.com/pithings/unkernel/pull/100)

Two later unkernel patches follow. One limits FUSE directory reads to one page under `VMALLOC_FLAT`, which cannot map scattered pages ([`bba44ebc06bb803ec45043515c07b84eede027ea`](https://github.com/pithings/unkernel/commit/bba44ebc06bb803ec45043515c07b84eede027ea)). Roomette's uniprocessor kernel already reads one page at a time, because the bulk page allocator falls back to single pages without SMP. The patch keeps that true with SMP. The other adds `DUMMY_NUMDUMMIES`, which Roomette sets to 0 so that no `dummy0` appears at boot ([`a7daa0443d7e3a559ec2103a2da3e617addc53c5`](https://github.com/pithings/unkernel/commit/a7daa0443d7e3a559ec2103a2da3e617addc53c5)). A Roomette patch exports only the five symbols that the hosts read instead of every symbol, so that wasm-opt removes the functions that nothing calls. The kernel for several CPUs exports three more: `kw_secondary_entry`, where a CPU after the first begins, `__wasm_init_memory_flag`, which says that the shared memory has its data, and `kw_irq_word`, which each instance has for the address of its CPU's pending interrupts. [verify.mjs](verify.mjs) checks both lists.

Two Roomette patches make user memory cheaper for the host to keep track of. The port flushed the host's translations of a page after each page fault that mapped the page or widened its access. The host keeps a translation only of a walk that found what the access needs, so such a flush never found anything to drop, and the first patch leaves it out, which saves a call to the host for each page fault. The second lets the host keep the translations of the seven address spaces that a CPU ran before the one that runs, as a processor with address-space IDs does. Each flush of an mm advances the mm's generation, and on a switch the CPU has the host take an mm's translations back only if the mm's generation is still the one that the CPU left it at (`kw_switch_pgd()`). A host that keeps one address space's translations and drops them when the page table changes, as the browser's does, sees no difference.

The devices beyond the console are virtio devices, which Linux has drivers for. Upstream's `kwvirtio` is their transport: host imports where a machine has registers, and split virtqueues that the host reads and fills in the guest's memory ([`drivers/virtio/kwvirtio.c`](patches/linux/wasm-kwvirtio-a-virtio-transport-to-the-JavaScript-h.patch), from unkernel at [`7bd38d8854f9e66c1c3c529c9afa37b138e3f038`](https://github.com/pithings/unkernel/tree/7bd38d8854f9e66c1c3c529c9afa37b138e3f038/kernel/patches/linux)). A transport of its own is what the port cannot do without: virtio-mmio and virtio-pci reach a device through memory that traps, which a WebAssembly memory does not have. The kernel has the stock drivers of the five devices that the Go host has:

| Driver | Device of the host | What the guest has |
| --- | --- | --- |
| virtio-blk (`CONFIG_VIRTIO_BLK`) | [`blk.go`](../../blk.go) | `/dev/vda`, `/dev/vdb`, …, with a queue for each CPU, flush, discard and write-zeroes |
| virtio-net (`CONFIG_VIRTIO_NET`) | [`net.go`](../../net.go) | `eth0`, with checksums and TCP segmentation left to the host in both directions |
| virtio-balloon (`CONFIG_VIRTIO_BALLOON`, `CONFIG_PAGE_REPORTING`) | [`balloon.go`](../../balloon.go) | free page reporting: memory that the guest frees goes back to the host |
| virtio-vsock (`CONFIG_VIRTIO_VSOCKETS`) | [`vsock`](../../vsock) | `AF_VSOCK` streams to the host |
| virtio-fs (`CONFIG_VIRTIO_FS`) | [`virtiofs`](../../virtiofs) | `mount -t virtiofs` of the host's directories |

Upstream's transport calls the host on CPU 0 alone, where a JavaScript host answers, and takes the interrupt there. A Roomette patch adds `KWVIRTIO_F_ANY_CPU`, which the Go host sets in the device IDs: every CPU then calls the host itself, and the host raises the interrupt on the CPU whose notification it answered, so that a request ends on the CPU that made it. For that the interrupt takes the edge flow (`handle_edge_irq()`), with which a CPU that finds another one in the handler leaves the interrupt pending for it instead of dropping it. The patch also lets the host say that an interrupt was for work of its own (`KWVIRTIO_INT_HOST`), makes room for 32 devices instead of 8, and widens the parent's DMA mask to 64 bits for guests above 4 GiB.

The series has 25 patches. It lost thirteen to stock Linux in two steps.

Seven went with the first virtio devices, and the configuration the options that they were for. The drivers `kwvsock` (sockets through imports of its own, which virtio-vsock replaces), `kwshm`, `kwinput` with its `sysrq` change, and `kwsnd` had no device in either host, which answered their probes with `-ENODEV`. 9p, with the `metatimeout` patch, was how a guest mounted a directory of the host over TCP before virtio-fs. `NET_DEVMEM` needs a DMA buffer, which nothing selects without DRM, so the patch that let it be turned off changed nothing. The input layer, ALSA and the network file systems menu are off.

Six went with the disks and the network:

- `kwblk`, upstream's block driver, and the Roomette patch that let every CPU submit to it (`KWBLK_F_ANY_CPU`): virtio-blk has a queue for each CPU. On one CPU it is as fast, and on four a small direct read or write takes half the time.
- `kwnet`, upstream's Ethernet driver, which copied every frame through imports on CPU 0: virtio-net sends from the CPU that has the packet, into buffers of the guest that the host reads and fills in place.
- `DUMMY_NUMDUMMIES` and `NF_CONNTRACK_HASHSIZE`, two options that set at build time what Linux takes as boot parameters: `dummy.numdummies=0` and `nf_conntrack.hashsize=1024` are in the command line that the bundle carries (`roomette.cmdline`, [bundle.mjs](bundle.mjs)), with `virtio_net.napi_tx=0`.
- A change to `map_anon_folio_pte_nopf()` that saved an atomic addition of zero for each anonymous page fault, which no measurement here shows.

[verify.mjs](verify.mjs) checks that the kernel imports the transport's nine functions and none of the removed drivers'. The patches are in the history of this directory and apply to the same tree, should a host get such a device.

What is left is the port and what it needs of the rest of the kernel:

| Patches | Why they stay |
| --- | --- |
| `wasm: …` (8) | The architecture, x86-64 user space beside arm64, the virtio transport, and what the hosts read of the kernel. |
| `kbuild`, `wasm: allow building with stock LLVM`, module information as a custom section | The build: Wasm objects where Kbuild expects ELF. |
| `VMALLOC_FLAT` and its followers in erofs, FUSE and the per-CPU allocator | The kernel's memory is one linear memory that it cannot remap: `vmalloc` returns memory that is contiguous already, and what maps scattered pages takes another way. |
| `sched`, `smp`, `kthread`, `workqueue` (4) | A Wasm stack cannot be switched from outside or interrupted: tasks stay on their CPU, and interrupts are taken where the kernel looks for them. |
| `eventpoll`, `seccomp` | x86-64 tasks, whose `epoll_event` is packed and whose system calls have other numbers. |
| `kernel: Allow arch-specific panic handling` | The port tells the host of a panic. A panic notifier would do, in the port's own code. |
| `mm: add drop_caches()`, `random: reseed`, `kthread: park points` | Snapshots of a running guest, which upstream's host takes and neither of Roomette's does. They could go with the port's snapshot code (`arch/wasm/kernel/park.c`), which would then no longer be upstream's. |

`kwbox` gained the guest's end of the sockets for programs that open files and TCP connections only: `kwbox vsock open` runs a program with descriptors that are streams to the host, `kwbox vsock listen` runs a program for each stream that the host opens, and `kwbox vsock forward` passes streams on to TCP ports of the guest's loopback.
