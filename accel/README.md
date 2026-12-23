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
| [`auto.Open`](auto) | The first of these that the host has. |

Leave this field unset for ordinary builds. Only an explicit request probes the host. `Run` returns startup failures to the caller, before the guest starts. Every backend needs a guest with one vCPU and up to 4 GiB of memory. They leave out ARM64 SVE and pointer authentication, and AMD64 AVX-512.

### What it is good for

Code that computes runs as it does on the host, and both backends answer reads of the clock without leaving the guest's user mode. What enters Linux costs more than with the translators, which call the kernel as a function: with KVM a system call or a page fault goes through the host's kernel and back.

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

### How the KVM backend works

The virtual machine holds the guest's user code and a [monitor](kvm/monitor_amd64.s) of a page in the CPU's privileged mode, which is the backend's own: Linux stays in Roomette. The monitor loads and saves the registers, answers reads of the clock and hands everything else to Roomette. The user code's page tables are shadows of Linux's, filled as it faults, in memory that no guest can reach. The guest's physical memory is Roomette's linear memory, so nothing is copied, and what the balloon gives back to the host goes from the virtual machine too. The page tables of 16 address spaces stay while others run.

## Implement a backend

A backend is trusted VMM code. It can see all of Linux's memory. Keep the VMM, the guest kernel and privileged CPU state inaccessible to user code. Roomette continues to own the WebAssembly kernel, devices, scheduling and Linux system calls.

1. **Open one VM per guest.** Check the architecture and ABI version. The byte slice in `Config.Memory` has a stable base and size until `VM.Close` returns. Its backing pages may change. Use `ClockNS` to match the monotonic time source visible to Linux.
2. **Negotiate features.** Return the subset of `Config.Features` whose state the backend can preserve. Linux chooses which features to enable. Each `Entry` carries that selection. KVM and Capybara exclude ARM64 SVE and AMD64 AVX-512 state.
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

[macOS Hypervisor.framework](https://developer.apple.com/documentation/hypervisor/hv_vcpu_create%28_%3A_%3A_%3A%29) and [Windows Hypervisor Platform](https://learn.microsoft.com/en-us/virtualization/api/hypervisor-platform/funcs/whvcancelrunvirtualprocessor) are possible future backends. Both run a virtual machine as KVM does, so the monitor and the shadow page tables of [`kvm`](kvm) are a start: each needs its own host bindings, and a way to end a slice. Neither ships here. Roomette's VirtIO devices are independent of this choice.

### Tests

Run `go test ./accel/... . -run 'Test(Accelerator|Direct|Translate|DecodeExit|Open|VCPU)'` from the module root to exercise the interface without a hypervisor. On a host with `/dev/kvm`, `go test ./accel/kvm` tests the backend by itself, `go test . -run TestGuestKVM` boots guests with it, and `go test ./accel/kvm -bench .` measures its exits. In the Capybara checkout, `task test:mmu` boots both execution modes and checks the real backend in QEMU.
