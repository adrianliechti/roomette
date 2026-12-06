# The Linux patches

Linux 7.3.7 with the 22 patches of [`series`](series), which the build applies in that order with `git am`. This page says what each one does, why Roomette needs it and what could take its place, and then what the port itself consists of. The scripts and the helper that run in the guest, and the build's own files, are in [the build's README](../../README.md).

Ten patches are the port and Roomette's changes to it; twelve touch the rest of the kernel. Outside `arch/wasm` the series adds two files, the virtio transport `kwvirtio.c` and `mm/vmalloc-flat.c`, and 527 lines to 22 files that Linux has.

## Patches

### The build

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `NOMERGE: kbuild: Provide Wasm support in mk_elfconfig` | +20 | Lets `modpost` take Wasm objects. | Kbuild runs `modpost` in every build and expects ELF. | Nothing, until Kbuild knows Wasm. |
| `wasm: allow building with stock LLVM` | +15 | Leaves out section flags that LLVM's Wasm assembler refuses (`export.h`, the initramfs). | The build would need a patched assembler. | A patch to LLVM, beside the three linker patches that the build has already. |
| `wasm: emit built-in module information as a custom section` | +12 | Puts the `.modinfo` records in a custom section of the Wasm module. | Linux extracts `.modinfo` with `objcopy`, which finds no such section in Wasm. | Nothing. |

### Memory

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `mm: add VMALLOC_FLAT` | +334 | `vmalloc` returns memory that is contiguous and mapped already. | The kernel's memory is one linear memory, which it cannot remap. | Nothing. A kernel without an MMU would take `fork` and `mmap` from its programs. |
| `mm: allow percpu-km on SMP with a flat vmalloc` | +4 | The per-CPU areas are one contiguous block. | The usual allocator maps scattered pages. | Nothing, with several CPUs. |
| `fuse: limit readdir replies to one page with flat vmalloc` | +7, −2 | A directory read takes one page at a time: the next continues where the last ended. | FUSE maps the pages of the buffer with `vm_map_ram`, which a flat vmalloc does only for pages that follow each other, and the page allocator gives scattered ones on several CPUs. | A buffer of pages that follow each other: 32 lines, which a Roomette patch had for a while, and no faster (listing 50,000 files of a share takes 9 ms either way). Or the host's `max_pages` at 1, with no patch, which makes every FUSE request one page: reading a large file takes three and a half times as long. |

### Tasks and CPUs

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `sched: let an arch hold tasks on their CPU except where they can restart` | +295 | A task stays on the CPU that it started on, except at points where its stack may be dropped. | A task's kernel stack is a stack of one thread of the host. | In the Go host alone: a runtime that continues a kernel stack on any thread. Large, and not tried. |
| `kthread, workqueue: restart points for ARCH_TASKS_STAY_ON_CPU` | +105 | Marks where a kernel thread may start again on another CPU. | The other half of the patch above: per-CPU threads would stay on the wrong CPU. | The same. |
| `smp: let an arch wait for a csd and wake its waiter` | +9 | The sender of a call to another CPU sleeps for the answer instead of spinning. | A guest CPU is a thread that the host may not be running. | Without it, spinning on a host with fewer processors than the guest has CPUs. |
| `sched: let an arch poll its pending interrupts in cond_resched()` | +9 | Long loops in the kernel take the timer's tick. | Nothing interrupts Wasm code: a loop that waits for a tick would never end. | Checks for interrupts that the kernel's compiler puts at the end of every loop, which every loop would pay for. |

### x86-64 programs

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `eventpoll: pack the events of arch/wasm's x86-64 tasks` | +18 | Writes `epoll_event` in 12 bytes for an x86-64 task. | x86-64 packs the structure, arm64 does not. | Only x86-64 programs outside the kernel, as below. |
| `seccomp: let an arch pick a task's strict-mode syscalls` | +4 | Strict mode has x86-64's numbers for an x86-64 task. | The system calls have other numbers in the two ABIs. | The same. |

### The port

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `wasm: add the Wasm (WebAssembly) architecture` | +10679, 106 files | The architecture: entry, traps, signals, ptrace, page tables, time, several CPUs, the console. Upstream's, unchanged. | Linux has no port to Wasm. | Nothing. |
| `wasm: run x86-64 user space beside arm64` | +2740 | The x86-64 system calls, signal frames, registers and FPU state, chosen for each program at `exec`. | Programs and images for amd64. | An emulator in user space through `binfmt_misc`: without this patch and the two above, and without the host's translator, so several times slower. |
| `wasm: version the x86-64 vDSO symbols` | +24 | Exports the vDSO's functions at `LINUX_2.6`. | glibc and Go look them up by version. | No vDSO for x86-64: reading the clock is a system call then. |
| `wasm: no flush for a PTE that only gains access` | +27, −55 | Leaves out a call to the host for each page fault. | Speed: the host has nothing to drop for such a page. | Without it, a host call more for every fault. |
| `wasm: let the host keep the translations of recent address spaces` | +198 | The host keeps what it knows of seven address spaces besides the one that runs. | Speed: a switch between processes drops nothing. | Without it, a flush for every switch. |
| `wasm: kwvirtio, a virtio transport to the JavaScript host` | +465 | A virtio device's registers as calls of the host, and its queues in the guest's memory. Upstream's. | virtio-mmio and virtio-pci need memory that traps when it is read, which Wasm has not. | Nothing. |
| `wasm: kwvirtio: let every CPU call a host that answers on all of them` | +50 | A CPU notifies the host itself and takes the interrupt for what it asked. | The Go host answers on every CPU; upstream's transport goes through CPU 0. | It belongs in the patch above, upstream. |
| `wasm: no snapshots, profiler or host-requested sync` | −1921 | Takes `park.c`, `prof.c` and `sync.c` out of the port, with the interrupts of drivers that are gone. | Neither of Roomette's hosts uses them, and the snapshots needed three patches outside the port. | Leaving them in, with those three patches (park points for every kernel thread, `drop_caches()` for the kernel, a reseed of the random numbers). |
| `wasm: tell the host of a panic from a panic notifier` | +20, −19 | The port registers a panic notifier, the last of the chain, which flushes the console and ends the machine with the message. | The host learns of a panic and why. | The hook in `panic()` that the port had, a patch to `kernel/panic.c`. |
| `wasm: the console is virtio-console` | +49, −341 | Takes the port's console driver (`hvc_wasm`), standard input with its polling in the idle loop, the console's interrupt and its window size out of the port. What stays is a boot console on WASI's standard output, until `hvc0` registers. | The stock virtio-console driver is the console: `hvc0`, with input and a window size. | `hvc_wasm`, a driver of the port's own in `drivers/tty/hvc`, as before. |

## What the series no longer has

The series had 33 patches when Roomette took over the port, and 25 before the round that made it 21; the virtio console made it 22, with less of the port. [The build's README](../../README.md#port-history) has the history; in short:

| Gone | In its place |
| --- | --- |
| The drivers `kwblk`, `kwnet`, `kwvsock`, `kwshm`, `kwinput`, `kwsnd`, and 9p with its `metatimeout` | The kernel's own virtio drivers on `kwvirtio`: virtio-blk, virtio-net, virtio-vsock, virtio-fs, virtio-balloon. |
| The console driver `hvc_wasm`, with standard input, the console's interrupt and its window size | virtio-console, and a boot console on WASI's standard output until it is there. |
| `DUMMY_NUMDUMMIES`, `NF_CONNTRACK_HASHSIZE`, `NET_DEVMEM` | Boot parameters in the command line that the bundle carries. |
| `kernel: Allow arch-specific panic handling` | A panic notifier in the port. |
| `kthread: add park points`, `mm: add drop_caches()`, `random: reseed` | Nothing: they were for snapshots. |
| `erofs: work with a vmalloc that cannot map pages` | No compression in erofs (`EROFS_FS_ZIP` is off). A host keeps an image compressed and decompresses what the guest reads: package [`zdisk`](../../../../zdisk). |
| `wasm: export only what the host reads` | The list of exports in the build's [linker wrapper](../../llvm-wrapper.py), and a reference to `__start_init_stack` in the [CPU adapter](../../cpu.c), which the kernel's linker script needs defined. |

## What the port consists of

Everything here is in `arch/wasm` unless it says otherwise, after the patches above.

| Part | What it does | What for | What could take its place |
| --- | --- | --- | --- |
| `kwvirtio` (`drivers/virtio/kwvirtio.c`) | The virtio transport: nine calls of the host. | Every device: the console, disks, the network, the balloon, sockets, shares. | Nothing. |
| The boot console (`setup.c`) | The kernel's messages through WASI's standard output from the first line on, until `hvc0` registers. | Seeing why a boot failed before the virtio console was there; a host without virtio-console. | Nothing: the messages wait in the kernel's log until a console prints them, and a panic's message reaches the host anyway. |
| WASI (`wasi.c`, `time.c`, `random.c`, `reboot.c`) | The clock, idling, the command line, the initramfs, the first random numbers, the end of the machine. | Starting at all. | Nothing: it is the interface that Wasm hosts have. |
| The guest CPU (`asm/kw_emu.h`, `x86_*.c`, `mm/tlb.c`, `mm/fault.c`, and [`cpu.c`](../../cpu.c) of the build) | Hands a program's code to the host's translators, and tells them what to forget. | Running any program. | Nothing: it is the design. |
| `irq.c` | A word of the interrupts that the host raised, which the kernel looks at: the timer and virtio. | Every device. | See `cond_resched()` above. |
| `smp.c`, `wait.c`, `kw_spin_us=` | Starts CPUs through the host; a CPU that waits spins 20 µs and then sleeps. | Several CPUs. | Nothing. |
| `process.c`, `/proc/kwmove` | The switch between tasks on the host's stacks, tasks that move to another CPU, and counts of both. | Every task. | Nothing. |
| `kw.isa=`, `kw.x86isa=` | A guest with fewer CPU features than the host has. | Tests, and programs that a feature breaks. | Nothing. |

## Changing a patch

The patches are commits of a Linux tree at `c75c928bb4af01748aa107d9fb254e7ac79c49a9`, exported with `git format-patch` without signature, statistics and index lines, and with a commit of zeros. Apply the series to that commit with `git am`, change or add commits, and export them again. Roomette's own patches have the author `Roomette contributors <build@roomette.invalid>`; the others keep theirs. [`verify.mjs`](../../verify.mjs) checks what the built kernel imports and exports.
