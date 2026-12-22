# Direct execution backends

Roomette compiles its Linux kernel from WebAssembly and runs Linux applications on a separate user CPU. By default that CPU translates ARM64 and x86-64 instructions. An experimental [`accel.Backend`](accel.go) can run applications of the host architecture directly. The same guest can run a program of the other architecture through the translator.

## Select a backend

The first backend runs on Capybara OS. Build the launcher for `GOOS=linux` and the target CPU. Capybara implements the Linux syscall ABI used by the Go runtime plus a private call for shadow page tables.

```go
import (
	"context"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/accel/capybara"
)

func runLinux(ctx context.Context, cfg roomette.Config) error {
	cfg.Accelerator = capybara.Open
	return roomette.Run(ctx, cfg)
}
```

Leave this field unset for ordinary builds. Only an explicit request probes the host. `Run` returns startup failures to the caller. Use `errors.Is(err, accel.ErrUnavailable)` to detect an unsupported host. Capybara requires a compatible kernel, one vCPU and up to 4 GiB of page-aligned linear memory.

## Implement a backend

A backend is trusted VMM code. It can see all of Linux's memory. Keep the VMM, the guest kernel and privileged CPU state inaccessible to user code. Roomette continues to own the WebAssembly kernel, devices, scheduling and Linux system calls.

1. **Open one VM per guest.** Check the architecture and ABI version. The byte slice in `Config.Memory` has a stable base and size until `VM.Close` returns. Its backing pages may change. Use `ClockNS` to match the monotonic time source visible to Linux.
2. **Negotiate features.** Return the subset of `Config.Features` whose state the backend can preserve. Linux chooses which features to enable. Each `Entry` carries that selection. Capybara excludes ARM64 SVE and AMD64 AVX-512 state.
3. **Create a vCPU.** Roomette calls `NewVCPU`, `Run`, `Flush` and `Close` on the same locked OS thread. `Interrupt` may run concurrently when the context ends. It must wake a blocked run and cover a cancellation racing with entry. Bound every slice so Linux can handle timers and pending interrupts.
4. **Run user code.** Load the register frame at `Entry.RegistersOffset`, isolate the address space, and save the registers at an instruction boundary on exit. Use the [versioned Linux ABI](../tools/kernel/include/kw_emu.h) for `kw_regs` or `kw_x64_regs`. `Entry.CPUOffset` locates `kw_cpu`. Roomette writes the event and instruction counters.
5. **Invalidate cached mappings.** `VCPU.Flush` can name an inactive address space. Revoke the requested permissions before the next entry. A backend may always discard more mappings. `AllSpaces` includes stale mappings after a switch back from translated code.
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

Direct stores bypass the translators' code tracking. Roomette currently supports one vCPU, discards translated code on the switch back to direct execution and rejects `ROOMETTE_NATIVE=0`, `ROOMETTE_NATIVE_STATS` and `ROOMETTE_MIRROR=1` with a selected accelerator.

### Other hosts

[Linux KVM](https://docs.kernel.org/virt/kvm/api.html), [macOS Hypervisor.framework](https://developer.apple.com/documentation/hypervisor/hv_vcpu_create%28_%3A_%3A_%3A%29) and [Windows Hypervisor Platform](https://learn.microsoft.com/en-us/virtualization/api/hypervisor-platform/funcs/whvcancelrunvirtualprocessor) are possible future backends. Each would need its own host bindings, CPU setup, guest page tables, exception and syscall handling, and preemption. None ships here. Roomette's VirtIO devices are independent of this choice.

Run `go test ./accel/... . -run 'Test(Accelerator|Direct|Translate|DecodeExit|Open|VCPU)'` from the module root to exercise the interface without a hypervisor. In the Capybara checkout, `task test:mmu` boots both execution modes and checks the real backend in QEMU.
