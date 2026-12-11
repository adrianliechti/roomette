// The browser host of Roomette's kernel, in a worker (a module worker,
// which roomette.js starts): the browser's own WebAssembly engine runs the
// kernel (roomette.wasm), and cpu.wasm, Go compiled to WebAssembly, runs
// the guest's code for it (./cpu).
//
// The kernel switches between Linux tasks by switching stacks
// (wasm_switch_to), and waits for time or its devices when it is idle
// (poll_oneoff). JSPI does both: every task runs on a stack of its own
// that WebAssembly.promising makes, and those imports suspend it.
//
// The guest's devices are virtio-mmio devices (host/virtio.js), which the
// kernel's stock drivers serve: its console (host/console.js), its disks
// (host/blk.js, over what host/disk.js keeps them in), the browser's
// random numbers (host/entropy.js) and its sockets (host/vsock.js). The
// kernel names the disks in the order that it finds them in, so they come
// right after the console, as on the Go host.
//
// AArch64 and x86-64 code runs translated to WebAssembly where it can:
// cpu_run and cpu_x64_run call the translators' runtimes, and the guest CPU
// only for what those leave.
//
// The page (roomette.js) sends {type: "boot", ...} with what the guest is
// (see boot), and then {type: "input", data}, {type: "resize", columns,
// rows}, {type: "connect", port} with a MessagePort, {type: "listen",
// port}, {type: "unlisten", port}, {type: "stats", id}, {type: "disks",
// id} and {type: "stop"}. The worker sends {type: "ready", disks} once the
// kernel runs, {type: "output", data} with what the console prints, {type:
// "ports", tcp, udp} with the ports that the guest's programs listen on
// whenever they change, {type: "accept", port} with a MessagePort, {type:
// "exit", code}, {type: "error", message, stack, disk}, {type: "answer",
// id, data} to "stats" and "disks", and {type: "stopped"}.
//
// The guest's TCP ports are the page's too: a MessagePort that comes with
// "connect" is a stream to that port of the guest's loopback (connect,
// below), or with vsock: true to a port of the guest's AF_VSOCK sockets.
// The virtio-vsock device carries both, the first to kwbox loopback in the
// guest, which the Go host's shared localhost (Config.Loopback) uses too.
// And the page has ports for the guest's programs: after "listen" every
// stream that one of them opens to that port of the host (CID 2) is a
// MessagePort that comes with "accept".

import { Block } from "./host/blk.js";
import { Console } from "./host/console.js";
import { archive, join } from "./host/cpio.js";
import { open } from "./host/disk.js";
import { Entropy, fill } from "./host/entropy.js";
import { Bus, IRQ_CLOCK, Memory, gather } from "./host/virtio.js";
import { Sockets } from "./host/vsock.js";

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

// The ports of kwbox loopback (loopbackReport and loopbackRelay of
// roomette's loopback.go): the host's, where the guest reports its ports,
// and the guest's, where a stream that begins "t4 8080\n" is connected to
// port 8080 of the guest's loopback.
const LOOPBACK_REPORT = 0x6b770001;
const LOOPBACK_RELAY = 0x6b770002;

// The kernel's addresses have 32 bits, and one in the upper half of its
// memory reaches an import as a negative number: num is the address, and
// unsigned makes every number among a function's arguments what the kernel
// meant, which for a WASI call is an address, a length, a descriptor or
// flags.
const num = (v) => Number(v) >>> 0;
const unsigned = (f) => (...a) => f(...a.map((v) => (typeof v === "number" ? v >>> 0 : v)));

const encoder = new TextEncoder();
const decoder = new TextDecoder();

// The console's output goes to the page in batches.
let pending = [];
let flushQueued = false;
function print(chunk) {
  pending.push(chunk);
  if (!flushQueued) {
    flushQueued = true;
    setTimeout(flushOutput, 0);
  }
}
function flushOutput() {
  flushQueued = false;
  if (!pending.length) return;
  const all = pending.length === 1 ? pending[0] : gather(pending);
  pending = [];
  postMessage({ type: "output", data: all }, [all.buffer]);
}

// The guest, once it boots: its console, its sockets and its disks.
let guest = null;

// report tells the page of what stopped the guest, or kept it from
// starting: the error's message, its stack and, if a disk is why, which.
function report(err) {
  halt();
  postMessage({ type: "error", message: String(err && err.message || err), stack: err && err.stack, disk: err && err.disk });
}

// halt is the guest's end for what is outside it: its disks hold what it
// wrote, its streams fail, also those that are not this page's (sw.js),
// and the page has all that the console printed.
function halt() {
  closeDisks();
  guest?.sockets?.stopped("the guest is over");
  flushOutput();
}

// closeDisks has the disks' files hold what the guest wrote, and lets
// another guest have them. The guest's own writes end here.
function closeDisks() {
  const disks = guest ? guest.disks : [];
  if (guest) guest.disks = [];
  for (const d of disks) {
    try {
      d.close();
    } catch (err) {
      console.warn(`roomette: disk ${d.label}: ${err.message || err}`);
    }
    d.readOnly = true;
  }
}

// describe is a disk as the page sees it.
const describe = (d) => ({ device: d.device, name: d.label, size: d.size, readOnly: !!d.readOnly, ...d.info() });

// relay has a MessagePort be a stream's other end: {type: "data", data}
// both ways, {type: "end"} from either end for the end of what it sends,
// {type: "close"} for a stream that either end closed, and {type: "error",
// message} for one that failed. After the last two nothing more comes.
//
// With flow each side waits for the other: the port's end says {type:
// "took", n} once its reader has n of the bytes that came, and the guest
// sends no more than a buffer's worth ahead of that; and it hears {type:
// "sent", n} once the guest has n of the bytes that it wrote, which is
// when it may write as many again. Without flow everything is taken as
// it comes, which a port's end that says neither relies on. refused is
// what a stream that the guest did not take says.
function relay(c, channel, flow, refused) {
  c.manual = !!flow;
  c.ondata = (d) => channel.postMessage({ type: "data", data: d }, [d.buffer]);
  c.onend = () => channel.postMessage({ type: "end" });
  const last = (m) => {
    channel.postMessage(m);
    channel.close();
  };
  c.onerror = (why) => last({ type: "error", message: why === "refused" ? refused : why });
  c.onclose = () => last({ type: "close" });
  if (flow) {
    // Told in batches: a packet has a few KiB.
    let sent = 0;
    c.onsent = (n) => {
      sent += n;
      if (c.out.length && sent < SENT_BATCH) return;
      channel.postMessage({ type: "sent", n: sent });
      sent = 0;
    };
  }
  channel.onmessage = (e) => {
    const m = e.data;
    if (m.type === "data") {
      // What a stream that is over takes no more is as good as sent.
      const data = new Uint8Array(m.data);
      if (!c.write(data) && flow) channel.postMessage({ type: "sent", n: data.length });
    } else if (m.type === "took") c.took(m.n);
    else if (m.type === "end") c.end();
    else if (m.type === "close") {
      c.close();
      channel.close();
    }
  };
}
const SENT_BATCH = 64 << 10;

// connect relays a MessagePort to a TCP port of the guest's loopback, or
// to a port of its AF_VSOCK sockets.
function connect(port, vsock, flow, channel) {
  if (!guest?.sockets) {
    channel.postMessage({ type: "error", message: "the guest is not running" });
    return;
  }
  const c = guest.sockets.dial(vsock ? port : LOOPBACK_RELAY);
  if (!vsock) c.write(encoder.encode(`t4 ${port}\n`));
  relay(c, channel, flow, vsock ? `nothing of the guest listens on port ${port} of its sockets`
    : "the guest does not relay ports yet (kwbox loopback)");
}

// listen has the page take the streams that the guest's programs open to
// a port of the host: each is a MessagePort for the page.
function listen(port) {
  guest?.sockets?.listen(port, (c) => {
    const { port1, port2 } = new MessageChannel();
    relay(c, port1, true);
    postMessage({ type: "accept", port }, [port2]);
  });
}

onmessage = async (e) => {
  const msg = e.data;
  switch (msg.type) {
    case "boot":
      try {
        await boot(msg);
      } catch (err) {
        report(err);
      }
      break;
    case "input":
      guest?.console?.write(msg.data);
      break;
    case "resize":
      guest?.console?.resize(msg.columns, msg.rows);
      break;
    case "connect":
      connect(msg.port, msg.vsock, msg.flow, e.ports[0]);
      break;
    case "listen":
      if (msg.port !== LOOPBACK_REPORT) listen(msg.port);
      break;
    case "unlisten":
      if (msg.port !== LOOPBACK_REPORT) guest?.sockets?.unlisten(msg.port);
      break;
    case "stats":
      postMessage({ type: "answer", id: msg.id, data: guest?.stats?.() ?? null });
      break;
    case "disks":
      postMessage({ type: "answer", id: msg.id, data: guest ? guest.disks.map(describe) : [] });
      break;
    case "stop":
      // The page ends the guest: as a machine whose power goes, with what
      // its disks were told to keep.
      halt();
      postMessage({ type: "stopped" });
      break;
  }
};

// module compiles WebAssembly that is an address, bytes or a module.
async function module(source) {
  if (source instanceof WebAssembly.Module) return source;
  if (typeof source !== "string") return WebAssembly.compile(source);
  const res = await fetch(source);
  if (!res.ok) throw new Error(`${source}: ${res.status} ${res.statusText}`.trim());
  // A server that names another type for the file compiles from its bytes.
  if ((res.headers.get("Content-Type") || "").startsWith("application/wasm")) return WebAssembly.compileStreaming(res);
  return WebAssembly.compile(await res.arrayBuffer());
}

// boot starts the guest of a description, which roomette.js has checked:
// kernel, cpu (WebAssembly as addresses, bytes or modules), loader (the
// address of Go's wasm_exec.js), memory in MiB, cmdline and append for the
// kernel's command line, files and archives for the initramfs, disks,
// columns and rows of the console, and jit, hot, spec and options for the
// translators.
async function boot({
  kernel: kernelSource, cpu: cpuSource, loader, memory: memoryMiB = 256, cmdline, append,
  files, archives = [], disks: wanted = [], columns = 80, rows = 24,
  jit = true, hot = 0, spec = -1, options = {},
}) {
  if (guest) throw new Error("this worker has a guest already");
  if (typeof WebAssembly.Suspending !== "function" || typeof WebAssembly.promising !== "function") {
    throw new Error("this browser has no JavaScript Promise Integration for WebAssembly (JSPI), which Chrome and Edge have");
  }
  if (!Number.isInteger(memoryMiB) || memoryMiB < LEAST_MIB || memoryMiB > MOST_MIB) {
    throw new Error(`memory of ${memoryMiB} MiB: it must be from ${LEAST_MIB} to ${MOST_MIB}`);
  }
  // Go's loader, which defines globalThis.Go, the guest CPU and the
  // kernel, all at once.
  const [kernel, cpuModule] = await Promise.all([module(kernelSource), module(cpuSource), import(loader)]);
  const section = (name) => {
    const found = WebAssembly.Module.customSections(kernel, name);
    if (!found.length) throw new Error(`the kernel has no section ${name}: not a Roomette bundle`);
    return new Uint8Array(found[0]);
  };
  // The guest CPU: its main registers globalThis.roometteCPU.
  const go = new globalThis.Go();
  go.run(await WebAssembly.instantiate(cpuModule, go.importObject));
  const cpu = globalThis.roometteCPU;

  // The initramfs is the kernel's, and after it the archives and the
  // files that the page adds.
  const added = [...archives];
  if (files && files.size) added.push(archive(files));
  const initrd = join([section("roomette.initrd"), ...added]);
  // The kernel's own command line, unless the page has another.
  cmdline ||= decoder.decode(section("roomette.cmdline"));
  if (append) cmdline += " " + append;
  // The guest's rc starts kwbox loopback, which connects the streams of
  // connect to the ports of the guest's loopback.
  if (!/(^| )kw\.loopback=/.test(cmdline)) cmdline += " kw.loopback=1";

  // The disks, before the kernel that looks for them.
  const disks = [];
  try {
    for (const [i, d] of wanted.entries()) {
      const label = d.opfs ?? d.url ?? (d.blob ? d.blob.name || "a blob" : "memory");
      try {
        disks.push(Object.assign(await open(d, () => section("roomette.datadisk")), { label, device: "vd" + String.fromCharCode(97 + i) }));
      } catch (err) {
        throw Object.assign(new Error(`disk ${i} (${label}): ${err.message || err}`), { disk: i });
      }
    }
  } catch (err) {
    for (const d of disks) d.close();
    throw err;
  }
  guest = { disks };

  const pages = memoryMiB * 16; // of 64 KiB
  const memory = new WebAssembly.Memory({ initial: pages, maximum: pages });
  const mem = new Memory(memory);
  const bytes = () => mem.bytes();
  const data = () => mem.data();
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

  // The devices, in the order that the kernel finds them in. A disk that
  // cannot do what the guest asks says so on the browser's console, once
  // for each reason.
  let idleWaiter = null; // ends the idle kernel's wait (poll_oneoff)
  const cons = new Console(print, columns, rows);
  const sockets = new Sockets();
  const said = new Set();
  const failed = (d) => (err) => {
    const why = `roomette: disk ${d.label} (/dev/${d.device}): ${err.message || err}`;
    if (!said.has(why)) console.warn(why);
    said.add(why);
  };
  const bus = new Bus(mem, [cons, ...disks.map((d, i) => new Block(d, i, failed(d))), new Entropy(), sockets], () => {
    if (idleWaiter) idleWaiter();
  });
  // kwbox loopback reports the guest's ports here, a line with all of them
  // whenever they change: "t22 t8080 u53".
  sockets.listen(LOOPBACK_REPORT, (c) => {
    const lines = new TextDecoder();
    let text = "";
    const ports = (fields) => {
      const of = (kind) => fields.filter((f) => f[0] === kind && /^\d+$/.test(f.slice(1))).map((f) => Number(f.slice(1)));
      postMessage({ type: "ports", tcp: of("t"), udp: of("u") });
    };
    c.ondata = (d) => {
      text += lines.decode(d, { stream: true });
      const all = text.split("\n");
      text = all.pop();
      if (all.length) ports(all.pop().split(" "));
    };
    c.onend = c.onerror = () => ports([]);
  });
  Object.assign(guest, { console: cons, sockets, stats: () => cpu.jitStats() ?? null });

  const args = ["vmlinux", cmdline].map((a) => encoder.encode(a + "\0"));
  const handles = new Map(); // descriptor to position in the initramfs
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
      const name = decoder.decode(bytes().subarray(path, path + pathLen));
      if (dirfd !== 3 || name !== "initrd") return WASI.noent;
      const fd = nextFile++;
      handles.set(fd, 0);
      data().setUint32(fdOut, fd, true);
      return WASI.ok;
    },
    fd_close(fd) {
      handles.delete(fd);
      return WASI.ok;
    },
    fd_filestat_get(fd, out) {
      const stat = new Uint8Array(64);
      if (handles.has(fd)) {
        stat[16] = 4; // a regular file
        new DataView(stat.buffer).setBigUint64(32, BigInt(initrd.length), true);
      } else if (fd === 3) stat[16] = 3; // a directory
      else if (fd > 3) return WASI.badf;
      else stat[16] = 2; // a character device
      bytes().set(stat, out);
      return WASI.ok;
    },
    // Until its driver has the console, the kernel writes its messages
    // here.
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
      if (handles.has(fd)) {
        let pos = handles.get(fd);
        for (let i = 0; i < n; i++) {
          const buf = d.getUint32(iovs + 8 * i, true), len = d.getUint32(iovs + 8 * i + 4, true);
          const take = initrd.subarray(pos, pos + len);
          bytes().set(take, buf);
          pos += take.length;
          total += take.length;
          if (take.length < len) break;
        }
        handles.set(fd, pos);
      } else return WASI.badf;
      d.setUint32(read, total, true);
      return WASI.ok;
    },
    random_get(buf, len) {
      fill(bytes().subarray(buf, buf + len));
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
      if (wait <= 0 || bus.pending()) return answer();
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
      halt();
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

  // Input may go to the console once the guest runs its first program.
  const userCode = () => cons.begin();

  const roomette = {
    wasm_switch_to: switchTo,
    wasm_dump_stacktrace: (buf) => { bytes()[num(buf)] = 0; },
    wasm_mmio_read: (addr, size) => bus.read(addr, size),
    wasm_mmio_write: (addr, size, value) => bus.write(addr, size, value),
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
  bus.irqs = num(ex.wasm_host_irqs.value);
  // The kernel's wall clock is the browser's at boot, and runs on with the
  // monotonic clock, which a browser stops while the machine sleeps: once
  // the browser's wall clock moved 100 ms against it, the kernel sets its
  // own to the browser's again, as with the Go host (clock.go).
  let told = Date.now() - performance.now();
  setInterval(() => {
    const drift = Date.now() - performance.now();
    if (Math.abs(drift - told) >= 100) {
      told = drift;
      bus.raise(IRQ_CLOCK);
    }
  }, 1000);
  const abi = ex.kw_abi_version();
  if (abi !== 7 && abi !== 7n) throw new Error(`unsupported guest CPU ABI ${abi}`);
  fork = WebAssembly.promising(ex.ret_from_fork);
  WebAssembly.promising(ex._start)().catch(report);
  postMessage({
    type: "ready",
    memory: memoryMiB,
    translated: jit,
    disks: disks.map(describe),
  });
}
