// The guest's virtio devices (virtio 1.2): virtio-mmio devices, whose
// registers the kernel reads and writes through two imports, and split
// virtqueues in the guest's memory, which the host reads and fills in
// place, as the Go host's internal/virtio does. A device's registers are a
// window of MMIO_WINDOW bytes from MMIO_BASE on (WASM_MMIO_BASE in the
// kernel's asm/io.h), and a queue's addresses are offsets into the memory.
// The kernel finds the devices in the order of the bus, and names its
// disks in that order.

const MMIO_BASE = 1n << 40n;
const MMIO_WINDOW = 0x200n;
const F_VERSION_1 = 1n << 32n;
const STATUS_DRIVER_OK = 4;
const STATUS_FEATURES_OK = 8;
const IRQ_VIRTIO = 1 << 10; // WASM_IRQ_VIRTIO
// The kernel sets its wall clock to the host's again (WASM_IRQ_CLOCK).
export const IRQ_CLOCK = 1 << 12;

// What a device interrupts for: buffers that it returned, or a
// configuration that changed.
export const INT_RING = 1;
export const INT_CONFIG = 2;

// The kernel's memory, as bytes and as a view for numbers.
export class Memory {
  constructor(memory) {
    this.memory = memory;
    this.view = new Uint8Array(memory.buffer);
    this.numbers = new DataView(memory.buffer);
  }
  get size() {
    return this.memory.buffer.byteLength;
  }
  bytes() {
    return this.view.buffer === this.memory.buffer ? this.view : (this.view = new Uint8Array(this.memory.buffer));
  }
  data() {
    return this.numbers.buffer === this.memory.buffer ? this.numbers : (this.numbers = new DataView(this.memory.buffer));
  }
}

// The total length of some buffers.
export const size = (bufs) => bufs.reduce((n, b) => n + b.length, 0);

// The buffers as one array of their own: a copy.
export function gather(bufs) {
  const all = new Uint8Array(size(bufs));
  let at = 0;
  for (const b of bufs) all.set(b, (at += b.length) - b.length);
  return all;
}

export class Queue {
  constructor(mem, n, desc, avail, used) {
    Object.assign(this, { mem, n, desc, avail, used, next: 0, idx: 0 });
  }
  // The next chain that the driver made available, or null: its head and
  // its buffers, those that the device reads (out) and writes (in).
  pop() {
    const d = this.mem.data(), bytes = this.mem.bytes();
    if (this.next === d.getUint16(this.avail + 2, true)) return null;
    const head = d.getUint16(this.avail + 4 + 2 * (this.next % this.n), true);
    this.next = (this.next + 1) & 0xffff;
    const chain = { head, out: [], in: [] };
    for (let i = head, k = 0; k < this.n; k++) {
      const at = this.desc + 16 * i;
      const addr = Number(d.getBigUint64(at, true)), len = d.getUint32(at + 8, true);
      const flags = d.getUint16(at + 12, true);
      (flags & 2 ? chain.in : chain.out).push(bytes.subarray(addr, addr + len));
      if (!(flags & 1)) break;
      i = d.getUint16(at + 14, true);
    }
    return chain;
  }
  // Returns a chain to the driver, with how much the device wrote to it.
  push(head, len) {
    const d = this.mem.data();
    const at = this.used + 4 + 8 * (this.idx % this.n);
    d.setUint32(at, head, true);
    d.setUint32(at + 4, len, true);
    this.idx = (this.idx + 1) & 0xffff;
    d.setUint16(this.used + 2, this.idx, true);
  }
  // The driver asked for no interrupt (VRING_AVAIL_F_NO_INTERRUPT).
  quiet() {
    return this.mem.data().getUint16(this.avail, true) & 1;
  }
}

// A device of the bus: its ID, the features that it offers besides
// VIRTIO_F_VERSION_1, its configuration space and the sizes of its queues.
// kick is the driver's notification of a queue, and stopped its reset of a
// device that worked.
export class Device {
  constructor(id, { features = 0n, config = new Uint8Array(0), queues = [] } = {}) {
    Object.assign(this, { id, features, config, sizes: queues, bus: null });
    this.clear();
  }
  // What a driver has not set up: the state of a device after a reset.
  clear() {
    Object.assign(this, {
      queues: [], setup: [], live: false, pending: 0, status: 0, accepted: 0n, deviceSel: 0, driverSel: 0, queueSel: 0,
    });
  }
  kick() {}
  stopped() {}
  // Interrupts the kernel: for buffers that the device returned, unless
  // told what else for.
  interrupt(what = INT_RING) {
    this.pending |= what;
    if (this.bus) this.bus.raise();
  }
}

// The bus answers the kernel's reads and writes of the devices' registers
// (wasm_mmio_read and wasm_mmio_write): those of virtio-mmio's version 2
// (virtio 1.2, 4.2.2). Where there is no device they read as zeros.
export class Bus {
  // wake ends the idle kernel's wait.
  constructor(mem, devices, wake) {
    Object.assign(this, { mem, devices, wake, irqs: 0 });
    for (const dev of devices) dev.bus = this;
  }
  // irqs is where the kernel's word of pending interrupts is, once the
  // kernel is there: a device sets IRQ_VIRTIO in it and wakes the kernel,
  // and the worker IRQ_CLOCK.
  raise(bits = IRQ_VIRTIO) {
    if (this.irqs !== 0) {
      const d = this.mem.data();
      d.setUint32(this.irqs, d.getUint32(this.irqs, true) | bits, true);
    }
    this.wake();
  }
  // Whether the kernel has an interrupt to take.
  pending() {
    return this.irqs !== 0 && this.mem.data().getUint32(this.irqs, true) !== 0;
  }
  // The device whose registers have the address, and the offset in them.
  register(addr) {
    if (addr < MMIO_BASE) return [];
    return [this.devices[Number((addr - MMIO_BASE) / MMIO_WINDOW)], Number((addr - MMIO_BASE) % MMIO_WINDOW)];
  }
  read(addr, size) {
    const [dev, off] = this.register(addr);
    if (!dev) return 0n;
    if (off >= 0x100) {
      let v = 0n;
      for (let k = size - 1; k >= 0; k--) v = (v << 8n) | BigInt(dev.config[off - 0x100 + k] ?? 0);
      return v;
    }
    switch (off) {
      case 0x000: return 0x74726976n; // "virt"
      case 0x004: return 2n;
      case 0x008: return BigInt(dev.id);
      case 0x00c: return 0x45544d52n;
      case 0x010: return dev.deviceSel < 2 ? ((dev.features | F_VERSION_1) >> BigInt(32 * dev.deviceSel)) & 0xffffffffn : 0n;
      case 0x034: return BigInt(dev.sizes[dev.queueSel] ?? 0);
      case 0x044: return dev.queues[dev.queueSel] ? 1n : 0n;
      case 0x060: return BigInt(dev.pending);
      case 0x070: return BigInt(dev.status);
    }
    return 0n;
  }
  write(addr, _size, value) {
    const [dev, off] = this.register(addr);
    if (!dev) return;
    const v = Number(BigInt.asUintN(32, value));
    if (off in queueRegs) {
      // A queue's size and rings as the driver writes them, until it says
      // that the queue is ready; an address a half at a time.
      const q = dev.sizes[dev.queueSel] ? (dev.setup[dev.queueSel] ??= { num: 0, desc: 0, avail: 0, used: 0 }) : null;
      const name = queueRegs[off];
      if (q) q[name] = name === "num" ? v : half(q[name], off & 4, v);
      return;
    }
    switch (off) {
      case 0x014: dev.deviceSel = v; break;
      case 0x020:
        if (dev.driverSel < 2) {
          const shift = BigInt(32 * dev.driverSel);
          dev.accepted = (dev.accepted & ~(0xffffffffn << shift)) | (BigInt(v) << shift);
        }
        break;
      case 0x024: dev.driverSel = v; break;
      case 0x030: dev.queueSel = v; break;
      case 0x044: {
        const n = dev.sizes[dev.queueSel], q = dev.setup[dev.queueSel];
        dev.queues[dev.queueSel] = v && q && q.num && q.num <= n && !(q.num & (q.num - 1)) &&
          Math.max(q.desc, q.avail, q.used) < this.mem.size
          ? new Queue(this.mem, q.num, q.desc, q.avail, q.used) : undefined;
        break;
      }
      case 0x050: if (dev.live) dev.kick(v); break;
      case 0x064: dev.pending &= ~v; break;
      case 0x070: {
        if (v === 0) {
          const worked = dev.live;
          dev.clear();
          if (worked) dev.stopped();
          break;
        }
        // The driver reads the status back to see whether the device
        // takes the features.
        const offered = dev.features | F_VERSION_1;
        if (v & STATUS_FEATURES_OK && !(dev.status & STATUS_FEATURES_OK) &&
          (dev.accepted & ~offered || !(dev.accepted & F_VERSION_1))) {
          dev.status = v & ~STATUS_FEATURES_OK;
          break;
        }
        dev.status = v;
        // A device works once the driver took features that it has.
        if (v & STATUS_FEATURES_OK && v & STATUS_DRIVER_OK) dev.live = true;
        break;
      }
    }
  }
}

const half = (addr, high, v) => (high ? addr % 2 ** 32 + v * 2 ** 32 : addr - addr % 2 ** 32 + v);
const queueRegs = { 0x38: "num", 0x80: "desc", 0x84: "desc", 0x90: "avail", 0x94: "avail", 0xa0: "used", 0xa4: "used" };
