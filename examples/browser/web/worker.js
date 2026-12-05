// The browser host of Roomette's kernel, in a worker: the browser's own
// WebAssembly engine runs the kernel (roomette.wasm), and cpu.wasm, Go
// compiled to WebAssembly, runs the guest's code for it (../cpu).
//
// The kernel switches between Linux tasks by switching stacks
// (wasm_switch_to), and waits for time or input when it is idle
// (poll_oneoff). JSPI does both: every task runs on a stack of its own
// that WebAssembly.promising makes, and those imports suspend it.
//
// AArch64 and x86-64 code runs translated to WebAssembly where it can:
// cpu_run and cpu_x64_run call the translators' runtimes, and the guest CPU
// only for what those leave.
//
// The page sends {type: "start", memoryMiB, cmdline, jit} and then
// {type: "input", data} with what is typed; the worker sends {type:
// "output", data} with what the console prints, and {type: "exit", code}.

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
const ENODEV = -19;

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

// The console: output goes to the page in batches, input waits here.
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
let inputWaiter = null;
function addInput(chunk) {
  const next = new Uint8Array(input.length + chunk.length);
  next.set(input);
  next.set(chunk, input.length);
  input = next;
  if (inputWaiter) {
    const w = inputWaiter;
    inputWaiter = null;
    w();
  }
}

onmessage = async (e) => {
  const msg = e.data;
  if (msg.type === "input") addInput(new TextEncoder().encode(msg.data));
  if (msg.type === "stats") postMessage({ type: "stats", data: globalThis.roometteStats?.() ?? "none" });
  if (msg.type === "start") {
    try {
      await boot(msg);
    } catch (err) {
      postMessage({ type: "error", message: String(err && err.stack || err) });
    }
  }
};

async function boot({ memoryMiB = 256, cmdline = "console=hvc0 rdinit=/init", jit = true, hot = 0, spec = -1, options = {} }) {
  if (!Number.isInteger(memoryMiB) || memoryMiB < LEAST_MIB || memoryMiB > MOST_MIB) {
    throw new Error(`memory of ${memoryMiB} MiB: it must be from ${LEAST_MIB} to ${MOST_MIB}`);
  }
  // The guest CPU first: its main registers globalThis.roometteCPU.
  const go = new Go();
  const cpuInst = await WebAssembly.instantiateStreaming(fetch("cpu.wasm"), go.importObject);
  go.run(cpuInst.instance);
  const cpu = globalThis.roometteCPU;

  const kernel = await WebAssembly.compileStreaming(fetch("roomette.wasm"));
  const initrd = new Uint8Array(WebAssembly.Module.customSections(kernel, "roomette.initrd")[0]);
  const pages = memoryMiB * 16; // of 64 KiB
  memory = new WebAssembly.Memory({ initial: pages, maximum: pages });
  view = new Uint8Array(memory.buffer);
  const translator = cpu.attach(memory, jit, hot, spec, options);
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
  const boot = performance.now();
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
      if (fd === 0) {
        if (input.length === 0) return WASI.again;
        for (let i = 0; i < n && input.length > 0; i++) {
          const buf = d.getUint32(iovs + 8 * i, true), len = d.getUint32(iovs + 8 * i + 4, true);
          const take = input.subarray(0, len);
          bytes().set(take, buf);
          total += take.length;
          input = input.slice(take.length);
        }
      } else if (files.has(fd)) {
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
      else if (id <= 3) ns = BigInt(Math.round((performance.now() - boot) * 1e6));
      else return WASI.inval;
      data().setBigUint64(out, ns, true);
      return WASI.ok;
    },
    // The idle loop: a clock to wait for, and the console's input to wait
    // for too. Waiting suspends the task (JSPI) and lets the worker take
    // the page's messages.
    poll_oneoff: new WebAssembly.Suspending(unsigned((subs, events, n, count) => {
      const d = data();
      let clock = null, wait = Infinity, stdin = null;
      for (let i = 0; i < n; i++) {
        const s = subs + 48 * i;
        const tag = d.getUint8(s + 8);
        if (tag === 0) {
          let ns = d.getBigUint64(s + 24, true);
          if (d.getUint16(s + 40, true) & 1) {
            const now = d.getUint32(s + 16, true) === 0 ? BigInt(Date.now()) * 1000000n
              : BigInt(Math.round((performance.now() - boot) * 1e6));
            ns = ns > now ? ns - now : 0n;
          }
          const ms = Number(ns) / 1e6;
          if (ms <= wait) [wait, clock] = [ms, s];
        } else if (tag === 1 && d.getUint32(s + 16, true) === 0) stdin = s;
      }
      const answer = () => {
        const d = data();
        let k = 0;
        const event = (s, type) => {
          const e = events + 32 * k++;
          bytes().fill(0, e, e + 32);
          d.setBigUint64(e, d.getBigUint64(s, true), true); // userdata
          d.setUint8(e + 10, type);
        };
        if (stdin !== null && input.length > 0) event(stdin, 1);
        else if (clock !== null) event(clock, 0);
        d.setUint32(count, k, true);
        return WASI.ok;
      };
      if ((stdin !== null && input.length > 0) || wait <= 0) return answer();
      return new Promise((resolve) => {
        let timer = null;
        const done = () => {
          clearTimeout(timer);
          inputWaiter = null;
          resolve(answer());
        };
        if (stdin !== null) inputWaiter = done;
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

  const zero = { i32: () => 0, i64: () => 0n, void: () => {} };
  const roomette = {
    wasm_switch_to: switchTo,
    wasm_snapshot_point: zero.i32,
    wasm_dump_stacktrace: (buf) => { bytes()[num(buf)] = 0; },
    wasm_driver_console_size: () => (24 << 16) | 80,
    wasm_driver_block_info: () => ENODEV,
    wasm_driver_block_reap: zero.i64,
    wasm_driver_block_submit: zero.i32,
    wasm_driver_net_init: () => -1n,
    wasm_driver_net_rx_len: zero.i64,
    wasm_driver_net_recv: zero.i64,
    wasm_driver_net_send: zero.i64,
    // No virtio devices: the kernel asks for the first and makes none of
    // the transport's other calls.
    wasm_driver_virtio_init: () => ENODEV,
    wasm_driver_virtio_features: zero.i64,
    wasm_driver_virtio_set_features: zero.i32,
    wasm_driver_virtio_config: zero.void,
    wasm_driver_virtio_status: zero.void,
    wasm_driver_virtio_queue_max: zero.i32,
    wasm_driver_virtio_queue_set: zero.i32,
    wasm_driver_virtio_notify: zero.void,
    wasm_driver_virtio_interrupt: zero.i32,
    // The guest CPU: cpu.wasm. Addresses fit in a Number; what may not
    // travels as a decimal string.
    cpu_run: (c, regs) => (jit ? jitRun(0, num(c), num(regs)) : cpu.run(num(c), num(regs))),
    cpu_x64_run: (c, regs) => (jit ? jitRun(1, num(c), num(regs)) : cpu.runX64(num(c), num(regs))),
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
  const abi = ex.kw_abi_version();
  if (abi !== 4 && abi !== 6 && abi !== 4n && abi !== 6n) throw new Error(`unsupported guest CPU ABI ${abi}`);
  fork = WebAssembly.promising(ex.ret_from_fork);
  WebAssembly.promising(ex._start)().catch(report);
}

function report(err) {
  postMessage({ type: "error", message: String(err && err.stack || err) });
}
