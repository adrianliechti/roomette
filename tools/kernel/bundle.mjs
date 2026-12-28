// Append the boot files to the freshly linked kernel as Wasm custom sections:
// node bundle.mjs vmlinux.wasm roomette.wasm
import { readFileSync, writeFileSync } from "node:fs";
import { forEngine } from "./memory.mjs";

function uleb(value) {
    const bytes = [];
    do {
        const byte = value % 128;
        value = Math.floor(value / 128);
        bytes.push(value ? byte | 128 : byte);
    } while (value);
    return Buffer.from(bytes);
}

const kernel = readFileSync(process.argv[2]);
const module = new WebAssembly.Module(forEngine(kernel));
const parts = [kernel];
const files = [
    ["roomette.guest_arches", Buffer.from("arm64 amd64")],
    ["roomette.initrd", readFileSync("base.cpio")],
    // The kernel's command line, which a host passes on. Besides the console
    // and the first program:
    //  - virtio_net.napi_tx=0: the host's network device ends a sent packet
    //    where it is sent, so its driver need not be interrupted for each.
    //  - dummy.numdummies=0: no dummy0 interface at boot.
    //  - nf_conntrack.hashsize=1024: tables of 8 KiB each for connection
    //    tracking and NAT, instead of 1/16384 of the memory each (512 KiB
    //    above 1 GiB).
    //  - page_reporting.page_reporting_order=10: the balloon reports free
    //    memory in blocks of 4 MiB, which the host gives back whole. Linux
    //    reports pageblocks, which are 256 KiB in the kernel for several
    //    CPUs (smp.config), and the host would give back pieces of its huge
    //    pages.
    ["roomette.cmdline", Buffer.from("console=hvc0 rdinit=/init virtio_net.napi_tx=0 dummy.numdummies=0 nf_conntrack.hashsize=1024 page_reporting.page_reporting_order=10 kw.tsc=0,0")],
    ["roomette.datadisk", readFileSync("datadisk.gz")],
];
for (const [name, data] of files) {
    if (!data.length || WebAssembly.Module.customSections(module, name).length) {
        throw new Error(`empty or duplicate boot section ${name}`);
    }
    const label = Buffer.from(name);
    const length = uleb(label.length);
    parts.push(Buffer.from([0]), uleb(length.length + label.length + data.length), length, label, data);
}
writeFileSync(process.argv[3], Buffer.concat(parts));
