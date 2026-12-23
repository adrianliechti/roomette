# Direct execution backends

Roomette compiles its Linux kernel from WebAssembly and runs Linux applications on a separate user CPU. By default that CPU translates ARM64 and x86-64 instructions. An experimental [`accel.Backend`](accel.go) can run applications of the host architecture directly. The same guest can run a program of the other architecture through the translator.

## Select a backend

```go
import (
	"context"
	"errors"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/accel/auto"
)

func runLinux(ctx context.Context, cfg roomette.Config) error {
	cfg.Accelerator = auto.Open
	err := roomette.Run(ctx, cfg)
	if errors.Is(err, accel.ErrUnavailable) {
		cfg.Accelerator = nil // this host has none
		err = roomette.Run(ctx, cfg)
	}
	return err
}
```

| Backend | Host |
| --- | --- |
| [`capybara.Open`](capybara) | [Capybara OS](https://github.com/adrianliechti/capybara), which offers shadow page tables through a private system call. Build the launcher for `GOOS=linux`. |
| [`kvm.Open`](kvm) | Linux on ARM64 or AMD64 whose user can open `/dev/kvm`. The CPU needs nested paging, and AVX on AMD64 or 4 KiB pages in stage 2 on ARM64. |
| [`hvf.Open`](hvf) | macOS on Apple silicon, for a program [signed with an entitlement](#sign-a-program-for-macos). A process can run one such guest at a time. |
| [`auto.Open`](auto) | The first of these that the host has. |

The build tag `accel` makes `auto.Open` the default for a `Config` that leaves the field unset, on the systems that have a backend. Without the tag an unset field means the translators.

Only an explicit request, in the field or by a tag, probes the host. `Run` returns startup failures to the caller, before the guest starts. Every backend needs a guest with one vCPU and up to 4 GiB of memory. They leave out ARM64 SVE and pointer authentication, and AMD64 AVX-512.

### Sign a program for macOS

macOS gives a virtual machine only to a program with the entitlement `com.apple.security.hypervisor`. An ad hoc signature is enough on the Mac that built it:

```sh
go build -tags accel -o app .
codesign --sign - --force --entitlements tools/hvf/entitlements.plist app
```

Sign again after each build. [`tools/hvf/exec.sh`](../tools/hvf/exec.sh) does it for `go run` and `go test`: `go run -tags accel -exec "$PWD/tools/hvf/exec.sh" ./examples/hello`. Without the signature `hvf.Open` returns `accel.ErrUnavailable`.

### What it is good for

Code that computes runs as it does on the host, and every backend answers reads of the clock without leaving the guest's user mode. What enters Linux costs more than with the translators, which call the kernel as a function: with a hypervisor a system call or a page fault goes through the host's kernel and back.

These are host instructions per operation of a native program, counted by QEMU (`-icount`) for the translators and for KVM in the same nested virtual machine. They say nothing of what the CPU's transitions, caches and TLB add, so measure your workload on your hardware:

| Operation | AMD64 translated | AMD64 KVM | ARM64 translated | ARM64 KVM |
| --- | ---: | ---: | ---: | ---: |
| Step of a loop of arithmetic | 30 | 10 | 21 | 14 |
| Step of a pointer chase | 51 | 13 | 39 | 12 |
| Clock read (vDSO) | 1,640 | 270 | 5,260 | 348 |
| System call | 2,143 | 6,794 | 882 | 9,031 |
| Page fault | 15,201 | 18,986 | 8,531 | 16,054 |
| Switch between processes | 85,863 | 76,227 | 64,104 | 75,341 |
| Start of a process | 7.5 M | 7.3 M | 5.0 M | 7.2 M |

On an Apple M4 with macOS 27.3, the median of three runs of [`examples/bench`](../examples/bench) in seconds. `hvf` alone is with `ROOMETTE_SWITCH=0`:

| Workload | Translated | `hvf` alone | `hvf` |
| --- | ---: | ---: | ---: |
| `loop` | 0.749 | 0.240 | 0.241 |
| `sort` | 0.168 | 0.071 | 0.072 |
| `gzip` | 0.198 | 0.070 | 0.071 |
| `sha256` | 0.272 | 0.157 | 0.160 |
| `spawn x300` | 0.014 | 0.024 | 0.016 |
| `syscall x600k` | 0.048 | 0.646 | 0.068 |
| `ping-pong x20k` | 0.326 | 1.554 | 0.366 |

### Programs that change sides

On ARM64 Roomette translates a program while it calls Linux every microsecond or so, and runs it directly while it computes. A program starts translated, and Roomette [looks again](../direct_switch.go) every few hundred entries. While no program runs directly, Linux calls translated code without Go in between, as it does without a backend. `ROOMETTE_SWITCH=0` has every program of the host's architecture run directly.

A backend takes part if its VM implements `accel.Switcher`. What a program learns of its CPU must be the same on both sides, and the backend has to clean the caches when it maps an executable page. AMD64 does not take part yet, with KVM or on Capybara: there these programs always run directly.

### How the hypervisor backends work

`kvm` and `hvf` share [one implementation](internal/vmm). The virtual machine holds the guest's user code and a [monitor](internal/vmm/monitor_arm64.s) of a page in the CPU's privileged mode, which is the backend's own: Linux stays in Roomette. The monitor loads and saves the registers, answers reads of the clock and hands everything else to Roomette. The user code's page tables are shadows of Linux's, filled as it faults, in memory that no guest can reach. The guest's physical memory is Roomette's linear memory, so nothing is copied, and what the balloon gives back to the host goes from the virtual machine too. The page tables of 16 address spaces stay while others run.

## Implement a backend

A backend is trusted VMM code. It can see all of Linux's memory. Keep the VMM, the guest kernel and privileged CPU state inaccessible to user code. Roomette continues to own the WebAssembly kernel, devices, scheduling and Linux system calls.

1. **Open one VM per guest.** Check the architecture and ABI version. The byte slice in `Config.Memory` has a stable base and size until `VM.Close` returns. Its backing pages may change through `madvise`, but nothing replaces the mapping: a virtual machine of macOS would keep the old pages. Use `ClockNS` to match the monotonic time source visible to Linux.
2. **Negotiate features.** Return the subset of `Config.Features` whose state the backend can preserve. Linux chooses which features to enable. Each `Entry` carries that selection. All backends exclude ARM64 SVE and AMD64 AVX-512 state.
3. **Create a vCPU.** Roomette calls `NewVCPU`, `Run`, `Flush` and `Close` on the same locked OS thread. `Interrupt` comes from other goroutines at any time: for a device that has something for Linux, and when the context ends. It has a current run return soon, and must cover one that races with entry. Bound every slice so Linux can handle timers and pending interrupts.
4. **Run user code.** Load the register frame at `Entry.RegistersOffset`, isolate the address space, and save the registers at an instruction boundary on exit. Use the [versioned Linux ABI](../tools/kernel/include/kw_emu.h) for `kw_regs` or `kw_x64_regs`. `Entry.CPUOffset` locates `kw_cpu`. Roomette writes the event and instruction counters.
5. **Invalidate cached mappings.** `VCPU.Flush` can name an inactive address space. Revoke the requested permissions before the next entry. A backend may always discard more mappings. Mappings stay valid while translated programs run: Linux names those that change.
6. **Close resources.** Roomette waits for any interrupt callback, closes each vCPU, then closes the VM. Each constructor releases any resources it acquired if it fails. Run, flush and close errors propagate to the caller.

### Memory and exits

`AddressSpace.PhysicalBase` is the byte offset of guest physical address zero within linear memory. `PageTableRoot` is a guest physical byte address. Use `space.Translate(memory, virtualAddress, access)` to check one access against the current four-level Linux tables. The result is a byte offset in linear memory. A successful read grants no write permission. Respect user, accessed and dirty bits, including copy-on-write.

| Exit reason | Saved program counter | What Roomette does |
| --- | --- | --- |
| `Syscall` | Past the call | Return to Linux with the saved arguments. |
| `PageFault` | Faulting instruction | Recheck the requested access. Linux handles missing pages and protection faults. The interpreter handles valid pages the backend cannot represent. |
| `TimeSliceExpired` | Next instruction | Charge the remaining budget and return to Linux. |
| `InterpretOne` | Current instruction | Interpret one instruction, then resume direct execution if possible. |
| `InterpretSlice` | Current instruction | Interpret the remaining slice. |

Report the number of retired instructions when available. A zero count means unknown. Roomette charges at least one instruction for a syscall. An error ends the guest. The [Capybara backend](capybara/capybara.go) translates a private syscall into these results. [Roomette's execution loop](../direct.go) handles the Linux event record.

Direct stores bypass the translators' code tracking. Roomette currently supports one vCPU, compares translated pages with their code before the first run after a direct program, and rejects `ROOMETTE_NATIVE=0`, `ROOMETTE_NATIVE_STATS` and `ROOMETTE_MIRROR=1` with a selected accelerator.

### Other hosts

[Windows Hypervisor Platform](https://learn.microsoft.com/en-us/virtualization/api/hypervisor-platform/funcs/whvcancelrunvirtualprocessor) is a possible future backend, and so is macOS on Intel. Both run a virtual machine as KVM does, so the monitor and the shadow page tables of [`internal/vmm`](internal/vmm) are a start: each needs its own host bindings, and a way to end a slice. Neither ships here. Roomette's VirtIO devices are independent of this choice.

### Tests

Run `go test ./accel/... . -run 'Test(Accelerator|Direct|Translate|DecodeExit|Open|VCPU)'` from the module root to exercise the interface without a hypervisor. On a host with `/dev/kvm`, `go test ./accel/internal/vmm` tests the backend by itself, `go test . -run TestGuestHypervisor` boots guests with it, and `go test ./accel/internal/vmm -bench .` measures its exits. On a Mac add `-exec "$PWD/tools/hvf/exec.sh"`, or run `task hvf:test`. Without the signature these tests skip. In the Capybara checkout, `task test:mmu` boots both execution modes and checks the real backend in QEMU.
