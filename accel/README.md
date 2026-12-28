# Direct execution backends

Roomette compiles its Linux kernel from WebAssembly and runs Linux applications on a separate user CPU. That CPU translates ARM64 and x86-64 instructions, and where the host has an [`accel.Backend`](accel.go) it also runs applications of the host's architecture directly. The same guest can run a program of the other architecture through the translator.

## Which backend runs a guest

`roomette.Config.Accelerator` says it, and [`ROOMETTE_ACCEL`](../README.md#environment-variables) from outside the program:

| `Accelerator` | Effect |
| --- | --- |
| `nil` | As `auto.Open`, or the translators if it fails |
| `auto.Open` | The [backend that the host has](auto): Capybara's shadow MMU, KVM, or macOS's hypervisor. `Run` fails without one. |
| `kvm.Open`, `hvf.Open`, `capybara.Open` | That one, or `Run` fails |
| `accel.None` | None: the translators run everything |

A `Run` that fails for want of a backend returns `accel.ErrUnavailable`, before the guest starts, with the reason of each.

| Backend | Host |
| --- | --- |
| [`capybara.Open`](capybara) | [Capybara OS](https://github.com/adrianliechti/capybara), which offers shadow page tables through a private system call. Build the launcher for `GOOS=linux`. |
| [`kvm.Open`](kvm) | Linux on ARM64 or AMD64 whose user can open `/dev/kvm`. The CPU needs nested paging, and on ARM64 4 KiB pages in stage 2, on AMD64 the features of x86-64-v3 and XSAVEC. |
| [`hvf.Open`](hvf) | macOS on Apple silicon, for a program [signed with an entitlement](#sign-a-program-for-macos). A process can run one such guest at a time. |

Every backend needs a guest with one vCPU, up to 4 GiB of memory, and none of the settings that count or interpret every instruction. Without a request Roomette translates any other guest. Backends offer the features that the host's CPU has, without ARM64 SVE and pointer authentication, and without AMD64 AVX-512. The translators offer all that they implement, also on a CPU that lacks it. A guest with a backend does not see the others, translated or not: programs that look at what the CPU offers do without, and one that was built to need them ends with SIGILL. `accel.None` or `ROOMETTE_ACCEL=off` gives the guest all that the translators have.

### Sign a program for macOS

macOS gives a virtual machine only to a program with the entitlement `com.apple.security.hypervisor`. An ad hoc signature is enough on the Mac that built it:

```sh
go build -o app .
codesign --sign - --force --entitlements tools/hvf/entitlements.plist app
```

Sign again after each build. [`tools/hvf/exec.sh`](../tools/hvf/exec.sh) does it for `go run` and `go test`: `go run -exec "$PWD/tools/hvf/exec.sh" ./examples/hello`. Without the signature Roomette translates, and `hvf.Open` returns `accel.ErrUnavailable`. While one guest of the process has the virtual machine, others are translated.

### What it is good for

Code that computes runs as it does on the host, and every backend answers reads of the clock without leaving the guest's user mode. What enters Linux costs more than with the translators, which call the kernel as a function: with a hypervisor a system call or a page fault goes through the host's kernel and back.

What that adds up to depends on the host, so measure your workload on your hardware.

On an Apple M4 with macOS 27.3, the median of three runs of [`examples/bench`](../examples/bench) in seconds. `hvf` alone is with `ROOMETTE_DEBUG=direct=1`:

| Workload | Translated | `hvf` alone | `hvf` |
| --- | ---: | ---: | ---: |
| `loop` | 0.749 | 0.240 | 0.241 |
| `sort` | 0.168 | 0.071 | 0.072 |
| `gzip` | 0.198 | 0.070 | 0.071 |
| `sha256` | 0.272 | 0.157 | 0.160 |
| `spawn x300` | 0.014 | 0.024 | 0.016 |
| `syscall x600k` | 0.048 | 0.646 | 0.068 |
| `ping-pong x20k` | 0.326 | 1.554 | 0.366 |

On a Cortex-X925 with Linux 7.0, without a hypervisor below, the median of five:

| Workload | Translated | `kvm` alone | `kvm` |
| --- | ---: | ---: | ---: |
| `loop` | 1.166 | 0.373 | 0.377 |
| `sort` | 0.110 | 0.038 | 0.042 |
| `gzip` | 0.287 | 0.105 | 0.111 |
| `sha256` | 0.327 | 0.239 | 0.240 |
| `spawn x300` | 0.051 | 0.115 | 0.058 |
| `syscall x600k` | 0.044 | 1.253 | 0.060 |
| `ping-pong x20k` | 0.332 | 1.831 | 0.356 |

On an AMD EPYC 9V45 (Zen 5) with Linux 7.0, in a virtual machine of Azure, the median of three. KVM is nested there, and an exit takes 8 µs, which it does not on a machine of its own:

| Workload | Translated | `kvm` alone | `kvm` |
| --- | ---: | ---: | ---: |
| `loop` | 1.146 | 0.241 | 0.246 |
| `sort` | 0.135 | 0.050 | 0.053 |
| `gzip` | 0.349 | 0.089 | 0.093 |
| `sha256` | 0.356 | 0.249 | 0.240 |
| `spawn x300` | 0.079 | 0.487 | 0.096 |
| `syscall x600k` | 0.090 | 5.813 | 0.109 |
| `ping-pong x20k` | 0.457 | 7.687 | 0.486 |

### Programs that change sides

Roomette translates a program while it calls Linux every microsecond or so, and runs it directly while it computes. A program starts translated, and Roomette [looks again](../direct_switch.go) every few hundred entries. While no program runs directly, Linux calls translated code without Go in between, as it does without a backend. `ROOMETTE_DEBUG=direct=1` has every program of the host's architecture run directly.

A backend takes part if its VM's `CanSwitch` says so. What a program learns of its CPU must be the same on both sides, and on ARM64 the backend has to clean the caches when it maps an executable page. KVM is unavailable on a CPU where that is impossible. With KVM on AMD64 a program sees the translator's CPUID, without AVX-512. Capybara on AMD64 takes part where it can have CPUID fault in user mode, as under KVM: the interpreter then answers it. Elsewhere a program reads the CPUID of the machine there, and always runs directly.

### How the hypervisor backends work

`kvm` and `hvf` share [one implementation](internal/vmm). The virtual machine holds the guest's user code and a [monitor](internal/vmm/monitor_arm64.s) of a page in the CPU's privileged mode, which is the backend's own: Linux stays in Roomette. The monitor loads and saves the registers, answers reads of the clock and hands everything else to Roomette. The user code's page tables are shadows of Linux's, filled as it faults, in memory that no guest can reach. The guest's physical memory is Roomette's linear memory, so nothing is copied, and what the balloon gives back to the host goes from the virtual machine too. The page tables of 16 address spaces stay while others run.

## Implement a backend

A backend is trusted VMM code. It can see all of Linux's memory. Keep the VMM, the guest kernel and privileged CPU state inaccessible to user code. Roomette continues to own the WebAssembly kernel, devices, scheduling and Linux system calls.

1. **Open one VM per guest.** `Open` runs before Linux starts, on any thread. Check the architecture and ABI version. The byte slice in `Config.Memory` has a stable base and size until `VM.Close` returns. Its backing pages may change through `madvise`, but nothing replaces the mapping: a virtual machine of macOS would keep the old pages. Use `ClockNS` to match the monotonic time source visible to Linux.
2. **Negotiate features.** Return the subset of `Config.Features` whose state the backend can preserve. Linux chooses which features to enable. Each `Entry` carries that selection. All backends exclude ARM64 SVE and AMD64 AVX-512 state.
3. **Create a vCPU.** Roomette calls `NewVCPU`, `Run`, `Flush` and `Close` on the same locked OS thread. `Interrupt` comes from other goroutines at any time: for a device that has something for Linux, and when the context ends. It has a current run return soon, and must cover one that races with entry. Bound every slice so Linux can handle timers and pending interrupts.
4. **Run user code.** Load the register frame at `Entry.RegistersOffset`, isolate the address space, and save the registers at an instruction boundary on exit. Use the [versioned Linux ABI](../tools/kernel/include/kw_emu.h) for `kw_regs` or `kw_x64_regs`. `Entry.CPUOffset` locates `kw_cpu`. Roomette writes the event and instruction counters.
5. **Invalidate cached mappings.** `VCPU.Flush` can name an inactive address space. Revoke the requested permissions before the next entry. A backend may always discard more mappings. Mappings stay valid while translated programs run: Linux names those that change.
6. **Offer the CPU's counter, if it is the clock.** On AMD64 every read of the clock costs a trap, for `RDTSC` to give `ClockNS`. A host whose monotonic clock is the CPU's counter times a constant, on all CPUs and for as long as it runs, can implement `CounterVM`. Programs, translated or not, then read the counter itself, and the vDSO makes the time of it. Linux and macOS adjust their clocks to a time server, so `kvm` and `hvf` cannot. Capybara does.
7. **Close resources.** Roomette waits for any interrupt callback, closes each vCPU, then closes the VM. Each constructor releases any resources it acquired if it fails. Run, flush and close errors propagate to the caller.

### Memory and exits

`AddressSpace.PhysicalBase` is the byte offset of guest physical address zero within linear memory. `PageTableRoot` is a guest physical byte address. Use `space.Translate(memory, virtualAddress, access)` to check one access against the current four-level Linux tables. The result is a byte offset in linear memory. A successful read grants no write permission. Respect user, accessed and dirty bits, including copy-on-write.

| Exit reason | Saved program counter | What Roomette does |
| --- | --- | --- |
| `Syscall` | Past the call | Return to Linux with the saved arguments. |
| `PageFault` | Faulting instruction | Recheck the requested access. Linux handles missing pages and protection faults. The interpreter handles valid pages the backend cannot represent. |
| `TimeSliceExpired` | Next instruction | Charge the remaining budget and return to Linux. |
| `InterpretOne` | Current instruction | Interpret one instruction, then resume direct execution if possible. |
| `InterpretSlice` | Current instruction | Interpret the remaining slice. |

Report the number of retired instructions when available. A zero count means unknown. Roomette charges at least one instruction for a syscall. A backend that handles page faults without an exit reports how many in `Handled`, if each costs about as much as one: Roomette otherwise takes that time for computing. An error ends the guest. The [Capybara backend](capybara/capybara.go) translates a private syscall into these results. [Roomette's execution loop](../direct.go) handles the Linux event record.

Direct stores bypass the translators' code tracking. Roomette currently supports one vCPU, compares translated pages with their code before the first run after a direct program, and runs no guest on a backend with `ROOMETTE_DEBUG` set to `interpret=all`, `interpret=mirror` or `stats`.

### Other hosts

[Windows Hypervisor Platform](https://learn.microsoft.com/en-us/virtualization/api/hypervisor-platform/funcs/whvcancelrunvirtualprocessor) is a possible future backend, and so is macOS on Intel. Both run a virtual machine as KVM does, so the monitor and the shadow page tables of [`internal/vmm`](internal/vmm) are a start: each needs its own host bindings, and a way to end a slice. Neither ships here. Roomette's VirtIO devices are independent of this choice.

### Tests

Run `go test ./accel/... . -run 'Test(Accelerator|Direct|Translate|DecodeExit|Open|VCPU)'` from the module root to exercise the interface without a hypervisor. On a host with `/dev/kvm`, `go test ./accel/internal/vmm` tests the backend by itself, `go test . -run TestGuestHypervisor` boots guests with it, and `go test ./accel/internal/vmm -bench .` measures its exits. On a Mac add `-exec "$PWD/tools/hvf/exec.sh"`, or run `task hvf:test`. Without the signature these tests skip. In the Capybara checkout, `task test:mmu` boots both execution modes and checks the real backend in QEMU.
