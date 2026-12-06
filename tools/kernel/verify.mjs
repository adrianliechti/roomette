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
const imports = WebAssembly.Module.imports(wasm);
const cpus = several ? ["wasm_cpu_count", "wasm_cpu_start", "wasm_stack_drop", "wasm_init_flag"] : [];
for (const name of ["cpu_run", "cpu_x64_run", "cpu_x64_isa_supported", "cpu_x64_set_isa", "cpu_x64_load_segment", "cpu_flush", "cpu_clear", "cpu_set_isa", ...cpus]) {
    if (!imports.some(i => i.module === "roomette" && i.name === name && i.kind === "function")) {
        throw new Error(`missing Go host import ${name}`);
    }
}
if (imports.some(i => i.name.startsWith("kw_host_jit_")) ||
    WebAssembly.Module.exports(wasm).some(e => e.name === "kw_debug_run_ref") ||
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
// The kernel's devices are the host's virtio devices, its console among
// them: it has the transport's nine imports and none of the drivers that
// the port had for the console, disks, Ethernet, a display, input, sound,
// sockets of its own or shared memory.
const virtio = ["init", "features", "set_features", "config", "status", "queue_max", "queue_set", "notify", "interrupt"]
    .map(name => `wasm_driver_virtio_${name}`).sort().join(" ");
if (imports.filter(i => i.name.startsWith("wasm_driver_virtio_")).map(i => i.name).sort().join(" ") !== virtio) {
    throw new Error("the virtio transport's imports are not the nine that the host answers");
}
const unused = imports.find(i => /^wasm_driver_(console|block|net|fb|input|sound|vsock|shm)_/.test(i.name));
if (unused) {
    throw new Error(`unexpected import ${unused.name}: the kernel has no such driver`);
}
// Nor does it take snapshots of itself, sample its tasks for a profile or
// write its filesystems back when the host says so.
const gone = imports.find(i => /^wasm_(snapshot|prof|sync)/.test(i.name));
if (gone) {
    throw new Error(`unexpected import ${gone.name}: the port has no such service`);
}
if (WebAssembly.Module.customSections(wasm, ".modinfo").length) {
    throw new Error("unstripped built-in module metadata in the boot image");
}
for (const name of ["roomette.initrd", "roomette.datadisk", "roomette.cmdline"]) {
    const sections = WebAssembly.Module.customSections(wasm, name);
    if (sections.length !== 1 || !sections[0].byteLength) throw new Error(`missing ${name}`);
}
