// The browser host of Roomette's kernel, in a worker: the browser's own
// WebAssembly engine runs the kernel (roomette.wasm), and cpu.wasm, Go
// compiled to WebAssembly, runs the guest's code for it (../cpu).
//
// The kernel switches between Linux tasks by switching stacks
// (wasm_switch_to), and waits for time or its devices when it is idle
// (poll_oneoff). JSPI does both: every task runs on a stack of its own
// that WebAssembly.promising makes, and those imports suspend it.
//
// The console is a virtio-mmio device, a virtio-console, which the kernel's
// stock drivers serve: hvc0. Until the driver has it, the kernel writes its
// messages to standard output.
//
// AArch64 and x86-64 code runs translated to WebAssembly where it can:
// cpu_run and cpu_x64_run call the translators' runtimes, and the guest CPU
// only for what those leave.
//
// The page sends {type: "start", memoryMiB, cmdline, jit} and
// then {type: "input", data} with what is typed; the worker sends {type:
// "output", data} with what the console prints, and {type: "exit", code}.
//
// The guest's TCP ports are the page's too: {type: "connect", port} with
// a MessagePort is a stream to that port of the guest's loopback (connect,
// below), and the worker sends {type: "ports", tcp} with the ports that
// the guest's programs listen on whenever they change. A virtio-vsock
// device carries both, to and from kwbox loopback in the guest, which the
// Go host's shared localhost (Config.Loopback) uses too.
//
// The initramfs is the kernel's, and files.cpio after it: what the server
// adds (its -files), if anything.

importScripts("wasm_exec.js");

// Where the translators' runtimes leave, in 32-bit words of their memory,
// what the guest CPU's miss takes (wasm.MissHPSlot, SpacesSlot).
const MISS_HP = 8;
const SPACES = 9;

const WASI = { ok: 0, again: 6, badf: 8, fault: 21, inval: 28, io: 29, noent: 44 };

// The guest's memory in MiB, at least and at most. The kernel's addresses
// reach 4 GiB, and the guest CPU keeps a copy of the memory in its own,
// whose addresses reach as far and which it needs some of for itself.
const LEAST_MIB = 64;
const MOST_MIB = 3968;

let memory, view;
const bytes = () => (view.buffer === memory.buffer ? view : (view = new Uint8Array(memory.buffer)));
const data = () => new DataView(memory.buffer);
// The kernel's addresses have 32 bits, and one in the upper half of its
// memory reaches an import as a negative number: num is the address, and
// unsigned makes every number among a function's arguments what the kernel
// meant, which for a WASI call is an address, a length, a descriptor or
// flags.
const num = (v) => Number(v) >>> 0;
const unsigned = (f) => (...a) => f(...a.map((v) => (typeof v === "number" ? v >>> 0 : v)));

// The console: output goes to the page in batches, input waits here for
// the buffers of the virtio console's driver.
let pending = [];
let flushQueued = false;
function print(chunk) {
  pending.push(chunk);
  if (!flushQueued) {
    flushQueued = true;
    setTimeout(() => {
      flushQueued = false;
      const all = new Uint8Array(pending.reduce((n, c) => n + c.length, 0));
      let at = 0;
      for (const c of pending) all.set(c, (at += c.length) - c.length);
      pending = [];
      postMessage({ type: "output", data: all }, [all.buffer]);
    }, 0);
  }
}
let input = new Uint8Array(0);
let deliver = () => {}; // the virtio console's, once the kernel runs
let idleWaiter = null; // ends the idle kernel's wait (poll_oneoff)
function addInput(chunk) {
  const next = new Uint8Array(input.length + chunk.length);
  next.set(input);
  next.set(chunk, input.length);
  input = next;
  deliver();
}

// The guest's virtio devices (virtio 1.2): virtio-mmio devices, whose
// registers the kernel reads and writes through two imports, and split
// virtqueues in the guest's memory, which the host reads and fills in
// place, as the Go host's internal/virtio does. A device's registers are a
// window of MMIO_WINDOW bytes from MMIO_BASE on (WASM_MMIO_BASE in the
// kernel's asm/io.h), and a queue's addresses are offsets into the memory.
const MMIO_BASE = 1n << 40n;
const MMIO_WINDOW = 0x200n;
const VIRTIO_F_VERSION_1 = 1n << 32n;
const VIRTIO_STATUS_DRIVER_OK = 4;
const VIRTIO_STATUS_FEATURES_OK = 8;
const VIRTIO_INT_RING = 1;
const WASM_IRQ_VIRTIO = 1 << 10;

class Queue {
  constructor(n, desc, avail, used) {
    Object.assign(this, { n, desc, avail, used, next: 0, idx: 0 });
  }
  // The next chain that the driver made available, or null: its head and
  // its buffers, those that the device reads (out) and writes (in).
  pop() {
    const d = data();
    if (this.next === d.getUint16(this.avail + 2, true)) return null;
    const head = d.getUint16(this.avail + 4 + 2 * (this.next % this.n), true);
    this.next = (this.next + 1) & 0xffff;
    const chain = { head, out: [], in: [] };
    for (let i = head, k = 0; k < this.n; k++) {
      const at = this.desc + 16 * i;
      const addr = Number(d.getBigUint64(at, true)), len = d.getUint32(at + 8, true);
      const flags = d.getUint16(at + 12, true);
      (flags & 2 ? chain.in : chain.out).push(bytes().subarray(addr, addr + len));
      if (!(flags & 1)) break;
      i = d.getUint16(at + 14, true);
    }
    return chain;
  }
  // Returns a chain to the driver, with how much the device wrote to it.
  push(head, len) {
    const d = data();
    const at = this.used + 4 + 8 * (this.idx % this.n);
    d.setUint32(at, head, true);
    d.setUint32(at + 4, len, true);
    this.idx = (this.idx + 1) & 0xffff;
    d.setUint16(this.used + 2, this.idx, true);
  }
  // The driver asked for no interrupt (VRING_AVAIL_F_NO_INTERRUPT).
  quiet() {
    return data().getUint16(this.avail, true) & 1;
  }
}

// The guest's sockets (virtio-vsock, virtio 1.2, 5.10): streams between
// this worker and the guest's programs, as the Go host's vsock package has
// them. The host is CID 2 and the guest CID 3. A packet begins with a
// header of 44 bytes; the guest sends through the second queue, and the
// host through buffers that the guest keeps ready on the first.
const VSOCK_HOST = 2n;
const VSOCK_GUEST = 3n;
const VSOCK_HEADER = 44;
const OP_REQUEST = 1, OP_RESPONSE = 2, OP_RESET = 3, OP_SHUTDOWN = 4, OP_DATA = 5, OP_CREDIT_UPDATE = 6, OP_CREDIT_REQUEST = 7;
const SHUT_RECEIVE = 1, SHUT_SEND = 2;
// How much the guest may send that the host has not taken (buf_alloc).
// The host takes everything as it comes, so this only paces the guest.
const VSOCK_BUFFER = 1 << 20;
// The ports of kwbox loopback (loopbackReport and loopbackRelay of
// roomette's loopback.go): the host's, where the guest reports its ports,
// and the guest's, where a stream that begins "t4 8080\n" is connected to
// port 8080 of the guest's loopback.
const LOOPBACK_REPORT = 0x6b770001;
const LOOPBACK_RELAY = 0x6b770002;

// A stream: write and close for the host's end, and ondata, onend and
// onerror for what the guest does with its own.
class Stream {
  constructor(sockets, local, peer) {
    Object.assign(this, {
      sockets, local, peer,
      out: [], // what the host wrote that has not gone yet
      sent: 0, fwd: 0, told: 0, peerAlloc: 0, peerFwd: 0, peerShut: 0,
      open: false, dialing: false, closing: false, gone: false, ended: false,
      asked: false, crediting: false, queued: false,
      ondata: () => {}, onend: () => {}, onerror: () => {},
    });
  }
  write(chunk) {
    if (this.gone || this.closing || this.peerShut & SHUT_RECEIVE || !chunk.length) return;
    this.out.push(chunk);
    this.sockets.ready(this);
  }
  // Ends both directions, once what was written went.
  close() {
    if (this.gone || this.closing) return;
    this.closing = true;
    if (this.open) this.sockets.ready(this);
    else if (this.dialing) this.sockets.reset(this);
  }
  credit() {
    const used = (this.sent - this.peerFwd) >>> 0;
    return used < this.peerAlloc ? this.peerAlloc - used : 0;
  }
  end() {
    if (!this.ended) {
      this.ended = true;
      this.onend();
    }
  }
}

class Sockets {
  constructor(device, interrupt) {
    Object.assign(this, { device, interrupt, conns: new Map(), listeners: new Map(), ctl: [], streams: [], next: 1 << 30 });
  }
  key(local, peer) {
    return local + ":" + peer;
  }
  // A stream to a port of the guest. Whatever is written before the
  // guest answers goes once it has.
  dial(port) {
    const c = new Stream(this, this.next, port);
    this.next = this.next + 1 >= 2 ** 32 - 1 ? 1 << 30 : this.next + 1;
    c.dialing = true;
    this.conns.set(this.key(c.local, c.peer), c);
    this.control(c, OP_REQUEST);
    return c;
  }
  // Takes the streams that the guest opens to a port of the host.
  listen(port, accept) {
    this.listeners.set(port, accept);
  }
  // A packet without data for the guest.
  control(c, op, flags = 0) {
    this.ctl.push({ c, op, flags });
    this.pump();
  }
  reset(c) {
    this.drop(c);
    this.control(c, OP_RESET);
  }
  drop(c) {
    c.gone = true;
    this.conns.delete(this.key(c.local, c.peer));
  }
  // A stream with something to send waits for its turn, once.
  ready(c) {
    this.enqueue(c);
    this.pump();
  }
  enqueue(c) {
    if (!c.queued) {
      c.queued = true;
      this.streams.push(c);
    }
  }
  // The driver added buffers to a queue: the guest sent packets, or has
  // room for the host's.
  kick(q) {
    if (q === 1) this.receive();
    this.pump();
  }
  stop() {
    for (const c of this.conns.values()) {
      c.gone = true;
      c.onerror("the guest's sockets were reset");
    }
    this.conns.clear();
    this.ctl = [];
    this.streams = [];
  }
  receive() {
    const tx = this.device.live && this.device.queues[1];
    let taken = false, chain;
    while (tx && (chain = tx.pop())) {
      const size = chain.out.reduce((n, b) => n + b.length, 0);
      const packet = new Uint8Array(size);
      let at = 0;
      for (const b of chain.out) packet.set(b, (at += b.length) - b.length);
      this.packet(packet);
      tx.push(chain.head, 0);
      taken = true;
    }
    if (taken && !tx.quiet()) this.interrupt(this.device);
  }
  packet(b) {
    if (b.length < VSOCK_HEADER) return;
    const d = new DataView(b.buffer, b.byteOffset, b.length);
    const h = {
      srcCID: d.getBigUint64(0, true), dstCID: d.getBigUint64(8, true),
      srcPort: d.getUint32(16, true), dstPort: d.getUint32(20, true),
      len: d.getUint32(24, true), type: d.getUint16(28, true), op: d.getUint16(30, true),
      flags: d.getUint32(32, true), bufAlloc: d.getUint32(36, true), fwdCnt: d.getUint32(40, true),
    };
    if (h.len > b.length - VSOCK_HEADER) return;
    // The address of a packet without a stream, for its reset.
    const stranger = { local: h.dstPort, peer: h.srcPort, fwd: 0, gone: true };
    if (h.dstCID !== VSOCK_HOST || h.type !== 1) {
      if (h.op !== OP_RESET) this.control(stranger, OP_RESET);
      return;
    }
    let c = this.conns.get(this.key(h.dstPort, h.srcPort));
    if (!c) {
      const accept = this.listeners.get(h.dstPort);
      if (h.op !== OP_REQUEST || !accept) {
        if (h.op !== OP_RESET) this.control(stranger, OP_RESET);
        return;
      }
      c = new Stream(this, h.dstPort, h.srcPort);
      c.open = true;
      c.peerAlloc = h.bufAlloc;
      c.peerFwd = h.fwdCnt;
      this.conns.set(this.key(c.local, c.peer), c);
      this.control(c, OP_RESPONSE);
      accept(c);
      return;
    }
    c.peerAlloc = h.bufAlloc;
    c.peerFwd = h.fwdCnt;
    switch (h.op) {
      case OP_RESPONSE:
        if (!c.dialing || c.open) return this.fail(c, "the guest answered twice");
        c.open = true;
        break;
      case OP_DATA:
        if (!c.open) return this.fail(c, "the guest sent data before it answered");
        c.fwd = (c.fwd + h.len) >>> 0;
        if (h.len) c.ondata(b.slice(VSOCK_HEADER, VSOCK_HEADER + h.len));
        // The guest hears of the room in every packet that the host sends
        // it, and in one of its own once it could be short.
        if (!c.crediting && !c.gone && ((c.fwd - c.told) >>> 0) >= VSOCK_BUFFER / 4) {
          c.crediting = true;
          this.control(c, OP_CREDIT_UPDATE);
        }
        break;
      case OP_CREDIT_UPDATE:
        break;
      case OP_CREDIT_REQUEST:
        this.control(c, OP_CREDIT_UPDATE);
        break;
      case OP_SHUTDOWN:
        c.peerShut |= h.flags & (SHUT_RECEIVE | SHUT_SEND);
        if (c.peerShut & SHUT_RECEIVE) c.out = [];
        if (c.peerShut & SHUT_SEND) c.end();
        // The guest closed the stream and waits to hear that the host knows.
        if (c.peerShut === (SHUT_RECEIVE | SHUT_SEND)) this.reset(c);
        break;
      case OP_RESET:
        this.drop(c);
        if (c.dialing && !c.open) c.onerror("refused");
        else if (c.closing || c.ended) c.end();
        else c.onerror("reset");
        break;
      default:
        return this.fail(c, "unknown operation " + h.op);
    }
    // A writer that waited for the guest, or for room, has its turn again.
    if (!c.gone && (c.out.length || c.closing)) this.ready(c);
  }
  fail(c, why) {
    this.reset(c);
    c.onerror(why);
  }
  // Fills the guest's receive buffers: the packets without data first,
  // then the streams' data in turn, a buffer each. The used ring has them
  // in the order they are made, so one pump runs at a time; what is queued
  // while it runs, it sends too.
  pump() {
    const rx = this.device.live && this.device.queues[0];
    if (!rx || this.pumping) return;
    this.pumping = true;
    try {
      this.fill(rx);
    } finally {
      this.pumping = false;
    }
  }
  fill(rx) {
    let filled = false;
    for (;;) {
      // What goes next, before a buffer is taken for it.
      let c = null;
      if (!this.ctl.length) {
        while (this.streams.length) {
          const s = this.streams[0];
          if (!s.gone && s.open && ((s.out.length && s.credit() > 0) || (!s.out.length && s.closing))) {
            c = s;
            break;
          }
          this.streams.shift();
          s.queued = false;
          // No room at the guest's end: it says when its reader made some,
          // and asking once is for a guest that does not.
          if (!s.gone && s.open && s.out.length && !s.asked) {
            s.asked = true;
            this.ctl.push({ c: s, op: OP_CREDIT_REQUEST, flags: 0 });
          }
        }
        if (!c && !this.ctl.length) break;
      }
      const chain = rx.pop();
      if (!chain) break;
      const room = chain.in.reduce((n, b) => n + b.length, 0);
      if (room < VSOCK_HEADER) {
        rx.push(chain.head, 0);
        continue;
      }
      let packet;
      if (this.ctl.length) {
        const p = this.ctl.shift();
        packet = this.header(p.c, p.op, p.flags, 0);
      } else {
        this.streams.shift();
        c.queued = false;
        if (c.out.length) {
          const n = Math.min(room - VSOCK_HEADER, c.credit(), c.out.reduce((k, b) => k + b.length, 0));
          packet = new Uint8Array(VSOCK_HEADER + n);
          packet.set(this.header(c, OP_DATA, 0, n));
          for (let at = VSOCK_HEADER; at < packet.length;) {
            const take = c.out[0].subarray(0, packet.length - at);
            packet.set(take, at);
            at += take.length;
            if (take.length === c.out[0].length) c.out.shift();
            else c.out[0] = c.out[0].subarray(take.length);
          }
          c.sent = (c.sent + n) >>> 0;
          c.asked = false;
          // The other streams have their turn before the rest goes. Not
          // pump again from here: the packets go in the order they are
          // made.
          if (c.out.length || c.closing) this.enqueue(c);
        } else {
          // Closed, after all that was written: the guest answers with a
          // reset, for a stream that is no longer here.
          packet = this.header(c, OP_SHUTDOWN, SHUT_RECEIVE | SHUT_SEND, 0);
          this.drop(c);
        }
      }
      let at = 0;
      for (const b of chain.in) {
        if (at >= packet.length) break;
        const take = packet.subarray(at, at + b.length);
        b.set(take);
        at += take.length;
      }
      rx.push(chain.head, packet.length);
      filled = true;
    }
    if (filled && !rx.quiet()) this.interrupt(this.device);
  }
  // A packet's header, with what every packet of the stream has: its ends,
  // and how much the host took of the guest's data.
  header(c, op, flags, len) {
    const h = new Uint8Array(VSOCK_HEADER);
    const d = new DataView(h.buffer);
    d.setBigUint64(0, VSOCK_HOST, true);
    d.setBigUint64(8, VSOCK_GUEST, true);
    d.setUint32(16, c.local, true);
    d.setUint32(20, c.peer, true);
    d.setUint32(24, len, true);
    d.setUint16(28, 1, true); // a stream
    d.setUint16(30, op, true);
    d.setUint32(32, flags, true);
    d.setUint32(36, VSOCK_BUFFER, true);
    d.setUint32(40, c.fwd, true);
    c.told = c.fwd;
    if (op === OP_CREDIT_UPDATE) c.crediting = false;
    return h;
  }
}

// The guest's sockets once the kernel runs, and the TCP ports that its
// programs listen on, as kwbox loopback reports them.
let sockets = null;

// connect relays a MessagePort to a TCP port of the guest's loopback:
// {type: "data", data} both ways, {type: "close"} from the port's end and
// {type: "end"} or {type: "error", message} from the guest's.
function connect(port, channel) {
  if (!sockets) {
    channel.postMessage({ type: "error", message: "the guest is not running" });
    return;
  }
  const c = sockets.dial(LOOPBACK_RELAY);
  c.write(new TextEncoder().encode(`t4 ${port}\n`));
  c.ondata = (d) => channel.postMessage({ type: "data", data: d }, [d.buffer]);
  c.onend = () => channel.postMessage({ type: "end" });
  c.onerror = (why) => channel.postMessage({ type: "error", message: why === "refused"
    ? "the guest does not relay ports yet (kwbox loopback)" : why });
  channel.onmessage = (e) => {
    const m = e.data;
    if (m.type === "data") c.write(new Uint8Array(m.data));
    else if (m.type === "close") {
      c.close();
      channel.close();
    }
  };
}

onmessage = async (e) => {
  const msg = e.data;
  if (msg.type === "input") addInput(new TextEncoder().encode(msg.data));
  if (msg.type === "connect") connect(msg.port, e.ports[0]);
  if (msg.type === "stats") postMessage({ type: "stats", data: globalThis.roometteStats?.() ?? "none" });
  if (msg.type === "start") {
    try {
      await boot(msg);
    } catch (err) {
      postMessage({ type: "error", message: String(err && err.stack || err) });
    }
  }
};

async function boot({ memoryMiB = 256, cmdline, jit = true, hot = 0, spec = -1, options = {} }) {
  if (!Number.isInteger(memoryMiB) || memoryMiB < LEAST_MIB || memoryMiB > MOST_MIB) {
    throw new Error(`memory of ${memoryMiB} MiB: it must be from ${LEAST_MIB} to ${MOST_MIB}`);
  }
  // The guest CPU first: its main registers globalThis.roometteCPU.
  const go = new Go();
  const cpuInst = await WebAssembly.instantiateStreaming(fetch("cpu.wasm"), go.importObject);
  go.run(cpuInst.instance);
  const cpu = globalThis.roometteCPU;

  const kernel = await WebAssembly.compileStreaming(fetch("roomette.wasm"));
  let initrd = new Uint8Array(WebAssembly.Module.customSections(kernel, "roomette.initrd")[0]);
  // The files that the server adds (-files), where it serves any.
  const added = await fetch("files.cpio");
  const extra = added.ok ? new Uint8Array(await added.arrayBuffer()) : new Uint8Array(0);
  if (extra.length) {
    const both = new Uint8Array(((initrd.length + 3) & ~3) + extra.length);
    both.set(initrd);
    both.set(extra, both.length - extra.length);
    initrd = both;
  }
  // The kernel's own command line, unless the page has another.
  cmdline ||= new TextDecoder().decode(WebAssembly.Module.customSections(kernel, "roomette.cmdline")[0]);
  // The guest's rc starts kwbox loopback, which connects the streams of
  // connect to the ports of the guest's loopback.
  if (!/(^| )kw\.loopback=/.test(cmdline)) cmdline += " kw.loopback=1";
  const pages = memoryMiB * 16; // of 64 KiB
  memory = new WebAssembly.Memory({ initial: pages, maximum: pages });
  view = new Uint8Array(memory.buffer);
  // The guest's monotonic clock in nanoseconds: the kernel's clocksource,
  // and what the guest CPU's counter reads.
  const started = performance.now();
  const monotonic = () => Math.round((performance.now() - started) * 1e6);
  const translator = cpu.attach(memory, jit, hot, spec, options, monotonic);
  // Whether the runtimes were flushed since the guest CPU last ran.
  let flushedSince = false;
  const takeFlushed = () => {
    const f = flushedSince;
    flushedSince = false;
    return f;
  };
  // cpu_run and cpu_x64_run with the translators: run the runtime until it
  // leaves something to the guest CPU, give it that, and go on.
  const runtimes = translator && [translator.a64, translator.x64];
  const pcAt = [256, 128]; // where struct kw_regs and kw_x64_regs have the pc
  const lo = (v) => Number(v & 0xffffffffn);
  const hi = (v) => Number(v >> 32n);
  function jitRun(isa, c, regs) {
    const rt = runtimes[isa];
    for (;;) {
      let ev = rt.run(c, regs);
      if (ev >= 0) return ev;
      const d = data();
      const pc = d.getBigUint64(regs + pcAt[isa], true);
      const budget = d.getBigUint64(c + 24, true);
      const hp = rt.slots[MISS_HP], spaces = rt.slots[SPACES];
      ev = cpu.miss(isa, c, regs, ev, takeFlushed(), lo(pc), hi(pc), hp, spaces, lo(budget), hi(budget));
      if (ev >= 0) return ev;
      if (ev <= -2) {
        rt.exports.xput(lo(pc), hi(pc), hp);
        if (ev < -2) rt.exports.jcput(lo(pc), hi(pc), -3 - ev);
      }
    }
  }
  jit = !!translator;
  globalThis.roometteStats = () => cpu.jitStats();

  const args = ["vmlinux", cmdline].map((a) => new TextEncoder().encode(a + "\0"));
  const files = new Map(); // descriptor to position in the initramfs
  let nextFile = 4;

  const yielder = new MessageChannel();
  const wasi = {
    args_sizes_get(count, size) {
      const d = data();
      d.setUint32(count, args.length, true);
      d.setUint32(size, args.reduce((n, a) => n + a.length, 0), true);
      return WASI.ok;
    },
    args_get(argv, buf) {
      const d = data();
      args.forEach((a, i) => {
        d.setUint32(argv + 4 * i, buf, true);
        bytes().set(a, buf);
        buf += a.length;
      });
      return WASI.ok;
    },
    fd_prestat_get(fd, out) {
      if (fd !== 3) return WASI.badf;
      bytes().set([0, 0, 0, 0, 1, 0, 0, 0], out); // a directory with a name of one byte
      return WASI.ok;
    },
    path_open(dirfd, _lookup, path, pathLen, _oflags, _base, _inheriting, _fdflags, fdOut) {
      const name = new TextDecoder().decode(bytes().subarray(path, path + pathLen));
      if (dirfd !== 3 || name !== "initrd") return WASI.noent;
      const fd = nextFile++;
      files.set(fd, 0);
      data().setUint32(fdOut, fd, true);
      return WASI.ok;
    },
    fd_close(fd) {
      files.delete(fd);
      return WASI.ok;
    },
    fd_filestat_get(fd, out) {
      const stat = new Uint8Array(64);
      if (files.has(fd)) {
        stat[16] = 4; // a regular file
        new DataView(stat.buffer).setBigUint64(32, BigInt(initrd.length), true);
      } else if (fd === 3) stat[16] = 3; // a directory
      else if (fd > 3) return WASI.badf;
      else stat[16] = 2; // a character device
      bytes().set(stat, out);
      return WASI.ok;
    },
    fd_write(fd, iovs, n, written) {
      if (fd !== 1 && fd !== 2) return WASI.badf;
      const d = data();
      let total = 0;
      for (let i = 0; i < n; i++) {
        const buf = d.getUint32(iovs + 8 * i, true), len = d.getUint32(iovs + 8 * i + 4, true);
        print(bytes().slice(buf, buf + len));
        total += len;
      }
      d.setUint32(written, total, true);
      return WASI.ok;
    },
    fd_read(fd, iovs, n, read) {
      const d = data();
      let total = 0;
      if (files.has(fd)) {
        let pos = files.get(fd);
        for (let i = 0; i < n; i++) {
          const buf = d.getUint32(iovs + 8 * i, true), len = d.getUint32(iovs + 8 * i + 4, true);
          const take = initrd.subarray(pos, pos + len);
          bytes().set(take, buf);
          pos += take.length;
          total += take.length;
          if (take.length < len) break;
        }
        files.set(fd, pos);
      } else return WASI.badf;
      d.setUint32(read, total, true);
      return WASI.ok;
    },
    random_get(buf, len) {
      for (let at = 0; at < len; at += 65536) {
        crypto.getRandomValues(bytes().subarray(buf + at, buf + Math.min(len, at + 65536)));
      }
      return WASI.ok;
    },
    clock_time_get(id, _precision, out) {
      let ns;
      if (id === 0) ns = BigInt(Date.now()) * 1000000n;
      else if (id <= 3) ns = BigInt(monotonic());
      else return WASI.inval;
      data().setBigUint64(out, ns, true);
      return WASI.ok;
    },
    // The idle loop: a clock to wait for, or a device that raised an
    // interrupt (wake). Waiting suspends the task (JSPI) and lets the
    // worker take the page's messages.
    poll_oneoff: new WebAssembly.Suspending(unsigned((subs, events, n, count) => {
      const d = data();
      let clock = null, wait = Infinity;
      for (let i = 0; i < n; i++) {
        const s = subs + 48 * i;
        if (d.getUint8(s + 8) !== 0) continue;
        let ns = d.getBigUint64(s + 24, true);
        if (d.getUint16(s + 40, true) & 1) {
          const now = d.getUint32(s + 16, true) === 0 ? BigInt(Date.now()) * 1000000n
            : BigInt(monotonic());
          ns = ns > now ? ns - now : 0n;
        }
        const ms = Number(ns) / 1e6;
        if (ms <= wait) [wait, clock] = [ms, s];
      }
      // The clock's event, also where a device came first: the kernel
      // looks for its interrupts either way.
      const answer = () => {
        const d = data();
        let k = 0;
        if (clock !== null) {
          const e = events;
          bytes().fill(0, e, e + 32);
          d.setBigUint64(e, d.getBigUint64(clock, true), true); // userdata
          k = 1;
        }
        d.setUint32(count, k, true);
        return WASI.ok;
      };
      if (wait <= 0 || pendingIRQ()) return answer();
      return new Promise((resolve) => {
        let timer = null;
        const done = () => {
          clearTimeout(timer);
          idleWaiter = null;
          resolve(answer());
        };
        idleWaiter = done;
        if (wait !== Infinity) timer = setTimeout(done, wait);
      });
    })),
    // The kernel yields every 20 ms of user code: a turn of the event
    // loop, without the 4 ms that a timer waits at least, has this worker
    // take its messages (input) while the guest computes.
    sched_yield: new WebAssembly.Suspending(() => new Promise((resolve) => {
      yielder.port1.onmessage = () => resolve(WASI.ok);
      yielder.port2.postMessage(0);
    })),
    proc_exit: new WebAssembly.Suspending((code) => {
      postMessage({ type: "exit", code });
      return new Promise(() => {}); // the kernel stops here
    }),
  };

  for (const [name, f] of Object.entries(wasi)) {
    if (typeof f === "function") wasi[name] = unsigned(f);
  }

  // Linux tasks: each has a stack of its own. A task that switches away
  // waits on a promise that the task switching back to it resolves, with
  // the task that did. wasm_switch_to(prev, next, fresh, dead).
  let fork = null;
  const parked = new Map();
  const switchTo = new WebAssembly.Suspending((prev, next, fresh, dead) => {
    let resumed = null;
    if (!dead) resumed = new Promise((resolve) => parked.set(prev, resolve));
    if (fresh) {
      parked.delete(next);
      queueMicrotask(() => fork(prev, next).catch(report));
    } else {
      const resume = parked.get(next);
      if (!resume) throw new Error(`the kernel switched to unknown task ${next}`);
      parked.delete(next);
      queueMicrotask(() => resume(prev));
    }
    return resumed || new Promise(() => {}); // a dead task's stack is not run again
  });

  // The kernel's word of pending interrupts, once it runs: a device sets
  // WASM_IRQ_VIRTIO there and wakes an idle kernel.
  let irqWord = 0;
  const pendingIRQ = () => irqWord !== 0 && data().getUint32(irqWord, true) !== 0;
  const interrupt = (dev) => {
    dev.pending |= VIRTIO_INT_RING;
    if (irqWord !== 0) data().setUint32(irqWord, data().getUint32(irqWord, true) | WASM_IRQ_VIRTIO, true);
    if (idleWaiter) idleWaiter();
  };

  // The console, port 0 of a virtio-console device (virtio 1.2, 5.3): a
  // window of 80 columns and 24 rows (VIRTIO_CONSOLE_F_SIZE). The guest
  // writes to the second queue; input goes to the buffers that the driver
  // keeps ready on the first, once the guest runs its first program: the
  // driver drops what comes before its port is set up, and a device with
  // one port is not told when that is.
  let consoleOpen = false;
  const userCode = () => {
    if (!consoleOpen) {
      consoleOpen = true;
      deliver();
    }
  };
  const consoleDevice = {
    id: 3,
    features: 1n,
    config: new Uint8Array([80, 0, 24, 0]),
    sizes: [16, 16],
    kick(q) {
      const [rx, tx] = this.queues;
      if (q === 1 && tx) {
        let chain, written = false;
        while ((chain = tx.pop())) {
          for (const b of chain.out) print(b.slice());
          tx.push(chain.head, 0);
          written = true;
        }
        if (written && !tx.quiet()) interrupt(this);
      }
      if (q === 0 && rx) deliver();
    },
  };
  deliver = () => {
    const rx = consoleOpen && consoleDevice.live && consoleDevice.queues[0];
    let delivered = false, chain;
    while (rx && input.length > 0 && (chain = rx.pop())) {
      let n = 0;
      for (const b of chain.in) {
        const take = input.subarray(0, b.length);
        b.set(take);
        n += take.length;
        input = input.subarray(take.length);
      }
      rx.push(chain.head, n);
      delivered = true;
    }
    if (delivered && !rx.quiet()) interrupt(consoleDevice);
  };
  // Random numbers (virtio-rng, virtio 1.2, 5.4): the browser's, in every
  // buffer that the driver has for them. getRandomValues fills 64 KiB at
  // most at a time.
  const entropyDevice = {
    id: 4,
    features: 0n,
    config: new Uint8Array(0),
    sizes: [64],
    kick() {
      const q = this.queues[0];
      let filled = false, chain;
      while (q && (chain = q.pop())) {
        let n = 0;
        for (const b of chain.in) {
          for (let at = 0; at < b.length; at += 65536) crypto.getRandomValues(b.subarray(at, at + 65536));
          n += b.length;
        }
        q.push(chain.head, n);
        filled = true;
      }
      if (filled && !q.quiet()) interrupt(this);
    },
  };
  // The guest's sockets (virtio-vsock): its context ID in the
  // configuration, and queues for what the host sends, what the guest
  // sends and events, of which there are none.
  const socketDevice = {
    id: 19,
    features: 0n,
    config: new Uint8Array([Number(VSOCK_GUEST), 0, 0, 0, 0, 0, 0, 0]),
    sizes: [128, 128, 16],
    kick(q) {
      sockets.kick(q);
    },
  };
  sockets = new Sockets(socketDevice, (dev) => interrupt(dev));
  // kwbox loopback reports the guest's ports here, a line with all of them
  // whenever they change: "t22 t8080 u53". The page offers the TCP ones.
  sockets.listen(LOOPBACK_REPORT, (c) => {
    const lines = new TextDecoder();
    let text = "";
    const ports = (tcp) => postMessage({ type: "ports", tcp });
    c.ondata = (d) => {
      text += lines.decode(d, { stream: true });
      const all = text.split("\n");
      text = all.pop();
      if (all.length) ports(all.pop().split(" ").filter((f) => /^t\d+$/.test(f)).map((f) => Number(f.slice(1))));
    };
    c.onend = c.onerror = () => ports([]);
  });
  const devices = [consoleDevice, entropyDevice, socketDevice];
  // What a driver has not set up: the state of a device after a reset.
  const reset = (dev) => {
    if (dev === socketDevice && dev.live) sockets.stop();
    Object.assign(dev, {
      queues: [], setup: [], live: false, pending: 0, status: 0, accepted: 0n, deviceSel: 0, driverSel: 0, queueSel: 0,
    });
  };
  devices.forEach(reset);
  // The device whose registers have the address, and the offset in them.
  const register = (addr) => {
    if (addr < MMIO_BASE) return [];
    return [devices[Number((addr - MMIO_BASE) / MMIO_WINDOW)], Number((addr - MMIO_BASE) % MMIO_WINDOW)];
  };
  const offered = (dev) => dev.features | VIRTIO_F_VERSION_1;
  // A queue's size and rings as the driver writes them, until it says
  // that the queue is ready; an address a half at a time.
  const half = (addr, high, v) => (high ? addr % 2 ** 32 + v * 2 ** 32 : addr - addr % 2 ** 32 + v);
  const queueRegs = { 0x38: "num", 0x80: "desc", 0x84: "desc", 0x90: "avail", 0x94: "avail", 0xa0: "used", 0xa4: "used" };

  const roomette = {
    wasm_switch_to: switchTo,
    wasm_dump_stacktrace: (buf) => { bytes()[num(buf)] = 0; },
    // The registers of virtio-mmio's version 2 (virtio 1.2, 4.2.2), for
    // the devices above; where there is no device they read as zeros.
    wasm_mmio_read: (addr, size) => {
      const [dev, off] = register(addr);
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
        case 0x010: return dev.deviceSel < 2 ? (offered(dev) >> BigInt(32 * dev.deviceSel)) & 0xffffffffn : 0n;
        case 0x034: return BigInt(dev.sizes[dev.queueSel] ?? 0);
        case 0x044: return dev.queues[dev.queueSel] ? 1n : 0n;
        case 0x060: return BigInt(dev.pending);
        case 0x070: return BigInt(dev.status);
      }
      return 0n;
    },
    wasm_mmio_write: (addr, size, value) => {
      const [dev, off] = register(addr);
      if (!dev) return;
      const v = Number(BigInt.asUintN(32, value));
      if (off in queueRegs) {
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
            Math.max(q.desc, q.avail, q.used) < memory.buffer.byteLength
            ? new Queue(q.num, q.desc, q.avail, q.used) : undefined;
          break;
        }
        case 0x050: if (dev.live) dev.kick(v); break;
        case 0x064: dev.pending &= ~v; break;
        case 0x070:
          if (v === 0) {
            reset(dev);
            break;
          }
          // The driver reads the status back to see whether the device
          // takes the features.
          if (v & VIRTIO_STATUS_FEATURES_OK && !(dev.status & VIRTIO_STATUS_FEATURES_OK) &&
            (dev.accepted & ~offered(dev) || !(dev.accepted & VIRTIO_F_VERSION_1))) {
            dev.status = v & ~VIRTIO_STATUS_FEATURES_OK;
            break;
          }
          dev.status = v;
          // A device works once the driver took features that it has.
          if (v & VIRTIO_STATUS_FEATURES_OK && v & VIRTIO_STATUS_DRIVER_OK) dev.live = true;
          break;
      }
    },
    // The guest CPU: cpu.wasm. Addresses fit in a Number; what may not
    // travels as a decimal string.
    cpu_run: (c, regs) => (userCode(), jit ? jitRun(0, num(c), num(regs)) : cpu.run(num(c), num(regs))),
    cpu_x64_run: (c, regs) => (userCode(), jit ? jitRun(1, num(c), num(regs)) : cpu.runX64(num(c), num(regs))),
    cpu_flush: (_c, start, end) => {
      if (!translator) return cpu.flush(String(start), String(end));
      // The runtimes forget the range now; the guest CPU, when it next
      // runs (takeFlushed).
      const a = [Number(start & 0xffffffffn), Number(start >> 32n), Number(end & 0xffffffffn), Number(end >> 32n)];
      translator.a64.flush(...a);
      translator.x64.flush(...a);
      flushedSince = true;
    },
    cpu_clear: () => (translator ? translator.clear() : cpu.clear()),
    cpu_set_isa: (_c, mask) => BigInt(cpu.setISA(String(mask))),
    cpu_x64_isa_supported: () => BigInt(cpu.x64ISA()),
    cpu_x64_set_isa: (_c, mask) => BigInt(cpu.setX64ISA(String(mask))),
    cpu_x64_load_segment: (regs, seg, sel) => {
      if (takeFlushed()) cpu.flushed();
      return BigInt(cpu.loadSegment(num(regs), seg, sel));
    },
  };

  const instance = await WebAssembly.instantiate(kernel, {
    env: { memory },
    wasi_snapshot_preview1: wasi,
    roomette,
  });
  const ex = instance.exports;
  irqWord = num(ex.wasm_host_irqs.value);
  const abi = ex.kw_abi_version();
  if (abi !== 7 && abi !== 7n) throw new Error(`unsupported guest CPU ABI ${abi}`);
  fork = WebAssembly.promising(ex.ret_from_fork);
  WebAssembly.promising(ex._start)().catch(report);
}

function report(err) {
  postMessage({ type: "error", message: String(err && err.stack || err) });
}
