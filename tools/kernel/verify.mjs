// Check a bundle, that its memory has addresses of as many bits as it should,
// and that it is for one CPU or for several: node verify.mjs roomette.wasm 64 several
import { readFileSync } from "node:fs";
import { forEngine, memory } from "./memory.mjs";

const bytes = readFileSync(process.argv[2]);
const wasm = new WebAssembly.Module(forEngine(bytes));
const { flags, most } = memory(bytes), bits = flags & 4 ? 64 : 32, several = process.argv[4] === "several";
if (!["one", "several"].includes(process.argv[4])) {
    throw new Error("for how many CPUs: one or several");
}
if (bits !== Number(process.argv[3])) {
    throw new Error(`a memory with addresses of ${bits} bits, not of ${process.argv[3]}`);
}
// The most memory that the kernel declares is the most that a guest gets:
// 128 GiB with 64-bit addresses (Roomette's MaxMemory), which is what the
// kernel is linked for, and 4 GiB with addresses of 32 bits.
if (most !== (bits === 64 ? 128 : 4) << 14) {
    throw new Error(`a memory of at most ${most / (1 << 14)} GiB`);
}
// A kernel for several CPUs has a memory that its instances share, one per CPU.
if (!!(flags & 2) !== several) {
    throw new Error(`a kernel for ${flags & 2 ? "several CPUs" : "one CPU"}, not for ${process.argv[4]}`);
}
// The kernel for several CPUs keeps its full barriers: smp_mb(), and the
// acquire and release accesses built on it, are atomic.fence, which
// Binaryen 133 took for an instruction that does nothing and removed. A
// CPU's store can then pass its later load, and a task that waits misses
// its wakeup. The kernel has thousands of them.
if (several && fences(bytes) < 1000) {
    throw new Error(`a kernel for several CPUs with ${fences(bytes)} memory barriers`);
}
// The kernel imports what its hosts have, and nothing else. It is linked
// with --import-undefined, so that a function that nothing defines is an
// import, which no host has: the kernel would build and not start. The
// imports are the memory; WASI's clocks, randomness, standard output and
// error (the boot console and a panic's message), idle, yield and exit, the
// command line and the initrd; and the Go host's, in module "roomette": the
// guest CPUs (cpu_*, which the CPU adapter calls), task switching, a stack
// trace and the registers of the virtio-mmio devices, the console's among
// them; with several CPUs, those that count and start them. The kernel
// has none of the drivers or transports that the port had for the
// console, disks, Ethernet, a display, input, sound, sockets of its own,
// shared memory or virtio (wasm_driver_*), no JIT of the port's CPU
// (kw_host_jit_*), and takes no snapshots of itself, samples no tasks for
// a profile and writes no filesystems back when the host says so
// (wasm_snapshot*, wasm_prof*, wasm_sync*).
const imports = WebAssembly.Module.imports(wasm);
const wasi = ["args_get", "args_sizes_get", "clock_time_get", "fd_close", "fd_filestat_get", "fd_prestat_get",
    "fd_read", "fd_write", "path_open", "poll_oneoff", "proc_exit", "random_get", "sched_yield"];
const host = ["cpu_clear", "cpu_flush", "cpu_run", "cpu_set_isa", "cpu_x64_isa_supported", "cpu_x64_load_segment",
    "cpu_x64_run", "cpu_x64_set_isa", "wasm_dump_stacktrace", "wasm_mmio_read", "wasm_mmio_write", "wasm_switch_to",
    ...(several ? ["wasm_cpu_count", "wasm_cpu_start", "wasm_init_flag", "wasm_stack_drop"] : [])];
const wanted = ["env.memory memory", ...wasi.map(n => `wasi_snapshot_preview1.${n} function`),
    ...host.map(n => `roomette.${n} function`)];
const have = imports.map(i => `${i.module}.${i.name} ${i.kind}`);
const missing = wanted.filter(i => !have.includes(i)), unexpected = have.filter(i => !wanted.includes(i));
if (missing.length || unexpected.length || have.length !== wanted.length) {
    throw new Error(`kernel imports: missing ${missing.join(", ") || "none"}; unexpected ${unexpected.join(", ") || "none"}`);
}
if (WebAssembly.Module.exports(wasm).some(e => e.name === "kw_debug_run_ref") ||
    WebAssembly.Module.customSections(wasm, "unkernel.kernel.smp.kwpatch").length) {
    throw new Error("unexpected embedded emulator or code to patch per CPU");
}
const exported = WebAssembly.Module.exports(wasm).map(e => e.name).sort().join(" ");
const expected = several
    ? "__wasm_init_memory_flag _start crc32c kw_abi_version kw_irq_word kw_secondary_entry ret_from_fork wasm_host_irqs"
    : "_start crc32c kw_abi_version ret_from_fork wasm_host_irqs";
if (exported !== expected) {
    throw new Error(`unexpected kernel exports: ${exported}`);
}
if (WebAssembly.Module.customSections(wasm, ".modinfo").length) {
    throw new Error("unstripped built-in module metadata in the boot image");
}
for (const name of ["roomette.initrd", "roomette.datadisk", "roomette.cmdline"]) {
    const sections = WebAssembly.Module.customSections(wasm, name);
    if (sections.length !== 1 || !sections[0].byteLength) throw new Error(`missing ${name}`);
}

// fences counts the bytes of atomic.fence (0xfe 0x03 0x00) in the module's
// code. An immediate can have them too, so the count is an estimate, which
// for a module with no barrier comes out at none.
function fences(b) {
    let p = 8;
    const number = () => {
        let v = 0, shift = 1, byte;
        do {
            byte = b[p++];
            v += (byte & 127) * shift;
            shift *= 128;
        } while (byte & 128);
        return v;
    };
    while (p < b.length) {
        const id = b[p++], size = number(), end = p + size;
        if (id === 10) {
            let n = 0;
            for (let i = p; i + 2 < end; i++) {
                if (b[i] === 0xfe && b[i + 1] === 0x03 && b[i + 2] === 0x00) n++;
            }
            return n;
        }
        p = end;
    }
    return 0;
}
