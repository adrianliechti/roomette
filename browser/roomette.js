// Roomette in a web page: Linux, booted in a worker of the page, with the
// browser's WebAssembly engine for the kernel and for the guest's ARM64 and
// x86-64 code.
//
//	import { boot } from "./roomette/roomette.js";
//
//	const vm = await boot({ disks: [{ opfs: "data", format: "data" }] });
//	vm.addEventListener("output", (e) => terminal.write(e.data));
//	terminal.onData((text) => vm.write(text));
//
// This module is the page's side. It starts worker.js, which is the host
// (the kernel's imports, its devices and the guest CPU's glue), and talks
// to it; the files beside it are found by its own address: worker.js and
// host/, roomette.wasm (the kernel, Roomette's 32-bit bundle), cpu.wasm
// (./cpu built for js/wasm) and wasm_exec.js (Go's loader). The kernel
// switches its tasks with JSPI, which Chrome and Edge have.
//
// A guest's disks are files of the origin's private file system (OPFS),
// images in Blobs or memory. Its TCP ports are streams of the page
// (connect), and with the service worker sw.js addresses of the page's
// origin, for a frame or a window (serve). See roomette.d.ts and README.md.

const beside = (name) => new URL(name, import.meta.url).href;
const absolute = (address) => new URL(address, globalThis.document ? document.baseURI : location.href).href;
const encoder = new TextEncoder();

// How much of the console's output is kept for a listener that is not
// there yet.
const EARLY = 1 << 20;

// How much a stream's writer may be ahead of the guest before it waits,
// and how much its reader takes before it says so.
const AHEAD = 256 << 10;
const TOOK = 64 << 10;

// The page's end of a stream whose other end is the worker's (relay of
// worker.js): {readable, writable, close}, and fail for a guest that is
// over. Each side waits for the other: the guest sends on as readable is
// read, and a write to writable takes as long as the guest needs to have
// room for it. The stream is over once the page or the guest closed it, or
// it failed: readable ends after what came, or fails, and a write fails.
function stream(port, what, over) {
  const chunks = []; // what came and was not read yet
  let done = false; // the guest sends no more
  let closed = false; // the stream is over
  let failure = null;
  let wanted = null; // gives readable what it waits for
  let resume = null; // lets the write go on that waits for the guest
  let took = 0, ahead = 0;
  const arrived = () => {
    const give = wanted;
    wanted = null;
    if (give) give();
  };
  const release = () => {
    const go = resume;
    resume = null;
    if (go) go();
  };
  const finish = () => {
    if (closed) return;
    closed = true;
    port.close();
    release();
    arrived();
    over();
  };
  const close = () => {
    if (!closed) port.postMessage({ type: "close" });
    finish();
  };
  const fail = (message) => {
    if (closed) return;
    failure = new Error(`roomette: ${what}: ${message}`);
    finish();
  };
  // The next of what there is for readable, if there is something.
  const feed = (controller) => {
    if (chunks.length) {
      const chunk = chunks.shift();
      controller.enqueue(chunk);
      took += chunk.length;
      if (took >= TOOK || !chunks.length) {
        port.postMessage({ type: "took", n: took });
        took = 0;
      }
    } else if (failure) controller.error(failure);
    else if (done || closed) controller.close();
    else return false;
    return true;
  };
  port.onmessage = (e) => {
    const m = e.data;
    if (closed) return;
    if (m.type === "data") chunks.push(new Uint8Array(m.data));
    else if (m.type === "end") done = true;
    else if (m.type === "error") return fail(m.message);
    else if (m.type === "close") return finish();
    else if (m.type === "sent") {
      ahead -= m.n;
      if (ahead <= AHEAD) release();
      return;
    } else return;
    arrived();
  };
  const readable = new ReadableStream({
    pull(controller) {
      if (feed(controller)) return undefined;
      return new Promise((resolve) => {
        wanted = () => {
          feed(controller);
          resolve();
        };
      });
    },
    // Nothing is given to a reader that left.
    cancel() {
      wanted = null;
      close();
    },
  });
  // One write at a time, which is how a WritableStream writes.
  const writable = new WritableStream({
    write(chunk) {
      if (failure) throw failure;
      if (closed) throw new Error(`roomette: ${what}: the stream is closed`);
      const data = typeof chunk === "string" ? encoder.encode(chunk)
        : chunk instanceof ArrayBuffer ? new Uint8Array(chunk.slice(0)) : new Uint8Array(chunk);
      ahead += data.length;
      port.postMessage({ type: "data", data }, [data.buffer]);
      return ahead > AHEAD ? new Promise((resolve) => (resume = resolve)) : undefined;
    },
    close() {
      if (!closed) port.postMessage({ type: "end" });
    },
    abort: close,
  });
  return { readable, writable, close, fail };
}

// bytes is what a source holds: bytes as they are, or those of a Blob, a
// Response, or an address that is fetched.
async function bytes(source) {
  if (source instanceof ArrayBuffer) return new Uint8Array(source.slice(0));
  if (ArrayBuffer.isView(source)) return new Uint8Array(source.buffer.slice(source.byteOffset, source.byteOffset + source.byteLength));
  if (source instanceof Blob) return new Uint8Array(await source.arrayBuffer());
  if (typeof source === "string" || source instanceof URL) source = await fetch(absolute(source));
  if (source instanceof Response) {
    if (!source.ok) throw new Error(`${source.url}: ${source.status} ${source.statusText}`.trim());
    return new Uint8Array(await source.arrayBuffer());
  }
  throw new TypeError("roomette: neither bytes, a Blob, a Response nor an address");
}

// WebAssembly for the worker: an address, which it compiles as it loads,
// a module, or bytes.
async function wasm(source, name) {
  if (source === undefined) return beside(name);
  if (typeof source === "string" || source instanceof URL) return absolute(source);
  if (source instanceof WebAssembly.Module) return source;
  return bytes(source);
}

// A disk as the worker opens it (host/disk.js).
function disk(d, i) {
  const kinds = ["opfs", "blob", "url", "data"].filter((k) => d && d[k] !== undefined);
  if (kinds.length !== 1) throw new TypeError(`roomette: disk ${i} needs one of opfs, blob, url and data`);
  if (d.size !== undefined && !(Number.isSafeInteger(d.size) && d.size > 0)) throw new TypeError(`roomette: disk ${i}: a size of ${d.size} bytes`);
  switch (kinds[0]) {
    case "opfs":
      if (typeof d.opfs !== "string" || !d.opfs) throw new TypeError(`roomette: disk ${i}: opfs is the disk's name`);
      if (d.format !== undefined && d.format !== "data") throw new TypeError(`roomette: disk ${i}: the format ${d.format}; there is "data"`);
      return { opfs: d.opfs, size: d.size, format: d.format, readOnly: !!d.readOnly, sync: d.sync !== false };
    case "blob":
      if (!(d.blob instanceof Blob)) throw new TypeError(`roomette: disk ${i}: blob is a Blob or a File`);
      return { blob: d.blob };
    case "url":
      return { url: absolute(d.url) };
    default:
      return bytes(d.data).then((data) => ({ data, readOnly: !!d.readOnly }));
  }
}

// boot starts a guest and resolves once its kernel runs: with a Machine.
// It rejects if the guest cannot start: a browser without JSPI, a kernel
// that is none, a disk that another page has open. Where a disk is why,
// the error's disk is that disk's index.
export async function boot(options = {}) {
  const {
    kernel, cpu, loader, worker, memory = 256, cmdline, append, files, archives = [], disks = [],
    columns = 80, rows = 24, jit = true, translator = {},
  } = options;
  const added = new Map();
  for (const [name, data] of files instanceof Map ? files : Object.entries(files || {})) {
    added.set(name, name.endsWith("/") ? null : typeof data === "string" ? encoder.encode(data) : await bytes(data));
  }
  const { hot = 0, spec = -1, ...switches } = translator;
  const message = {
    type: "boot",
    kernel: await wasm(kernel, "roomette.wasm"),
    cpu: await wasm(cpu, "cpu.wasm"),
    loader: loader === undefined ? beside("wasm_exec.js") : absolute(loader),
    memory, cmdline, append, columns, rows,
    files: added,
    archives: await Promise.all(archives.map(bytes)),
    disks: await Promise.all(disks.map(disk)),
    jit, hot, spec, options: switches,
  };
  const thread = new Worker(worker === undefined ? beside("worker.js") : absolute(worker), { type: "module", name: "roomette" });
  const vm = new Machine(thread);
  try {
    await vm.start(message);
  } catch (err) {
    thread.terminate();
    throw err;
  }
  return vm;
}

// A Machine is a guest that runs. Its events are MessageEvents: "output"
// with what the console printed (a Uint8Array), "ports" with the TCP ports
// that the guest's programs listen on, "exit" with the code of a guest
// that powered off (0), halted (1), restarted (2) or whose kernel panicked
// (253), and "error" with the Error that stopped it otherwise.
export class Machine extends EventTarget {
  #worker;
  #early = [];
  #earlyLength = 0;
  #heard = false;
  #asked = new Map();
  #next = 1;
  #done;
  #stopped = null;
  #over = false;
  #streams = new Set(); // the open streams' fail
  #listeners = new Map(); // what takes the guest's streams, by port

  /** The TCP ports that the guest's programs listen on. */
  ports = [];
  /** The UDP ports that they are bound to. */
  udpPorts = [];
  /** The guest's disks as they were when it started: {device, name, size,
   * readOnly, format, stored, free}. usage brings them up to date. */
  disks = [];
  /** The guest's memory in MiB. */
  memory = 0;
  /** Whether the guest's code runs translated to WebAssembly. */
  translated = false;
  /** Resolves when the guest is over: with its exit code, or with null
   * if it was terminated or stopped by an error. */
  exited = new Promise((resolve) => (this.#done = resolve));

  constructor(worker) {
    super();
    this.#worker = worker;
  }

  // start boots the worker's guest; boot calls it.
  start(message) {
    return new Promise((resolve, reject) => {
      let ready = false;
      const fail = (err) => {
        this.#end(null);
        if (!ready) reject(err);
        else this.dispatchEvent(new MessageEvent("error", { data: err }));
      };
      this.#worker.onerror = (e) => fail(new Error(e.message || "the worker failed to load"));
      this.#worker.onmessage = (e) => {
        const m = e.data;
        switch (m.type) {
          case "ready":
            ready = true;
            Object.assign(this, { disks: m.disks, memory: m.memory, translated: m.translated });
            resolve();
            break;
          case "output":
            this.#output(m.data);
            break;
          case "ports":
            this.ports = m.tcp.sort((a, b) => a - b);
            this.udpPorts = m.udp.sort((a, b) => a - b);
            this.dispatchEvent(new MessageEvent("ports", { data: this.ports }));
            break;
          case "answer":
            this.#asked.get(m.id)?.(m.data);
            this.#asked.delete(m.id);
            break;
          case "accept": {
            // A program of the guest opened a stream to a port of the
            // page's (listen).
            const s = this.#stream(e.ports[0], `port ${m.port} of the page`);
            const accept = this.#listeners.get(m.port);
            if (!accept) s.close();
            else {
              try {
                accept(s);
              } catch (err) {
                s.close();
                reportError(err);
              }
            }
            break;
          }
          case "exit":
            this.#end(m.code);
            this.dispatchEvent(new MessageEvent("exit", { data: m.code }));
            break;
          case "error": {
            // The worker's error, with the worker's stack, and the index
            // of the disk that is why, if one is.
            const err = new Error(m.message);
            if (m.stack) err.stack = m.stack;
            if (m.disk !== undefined) err.disk = m.disk;
            fail(err);
            break;
          }
          case "stopped":
            this.#stopped?.();
            break;
        }
      };
      const transfer = [message.kernel, message.cpu, ...message.archives].filter(ArrayBuffer.isView).map((b) => b.buffer);
      this.#worker.postMessage(message, transfer);
    });
  }

  // The guest is over: its worker, which holds its memory, goes. The
  // worker has closed the disks by then, or does not answer.
  #end(code) {
    if (this.#over) return;
    this.#over = true;
    this.#worker.terminate();
    this.ports = [];
    this.udpPorts = [];
    if (serving === this) serving = null;
    for (const answer of this.#asked.values()) answer(null);
    this.#asked.clear();
    this.#listeners.clear();
    // What the guest still had to say on its streams does not come.
    for (const fail of [...this.#streams]) fail("the guest is over");
    this.#streams.clear();
    this.#done(code);
  }

  // The page's end of a stream to the worker, which fails when the guest
  // is over.
  #stream(port, what) {
    const s = stream(port, what, () => this.#streams.delete(s.fail));
    this.#streams.add(s.fail);
    return { readable: s.readable, writable: s.writable, close: s.close };
  }

  // The console's output from before the first listener is kept for it:
  // a page that awaits boot and then listens sees the kernel's messages.
  #output(data) {
    if (this.#heard) {
      this.dispatchEvent(new MessageEvent("output", { data }));
      return;
    }
    this.#early.push(data);
    this.#earlyLength += data.length;
    while (this.#earlyLength > EARLY && this.#early.length > 1) this.#earlyLength -= this.#early.shift().length;
  }

  addEventListener(type, listener, options) {
    super.addEventListener(type, listener, options);
    if (type !== "output" || this.#heard) return;
    this.#heard = true;
    const early = this.#early;
    this.#early = [];
    queueMicrotask(() => {
      for (const data of early) this.dispatchEvent(new MessageEvent("output", { data }));
    });
  }

  /** Types text or bytes at the console, for the guest's programs to read. */
  write(data) {
    if (this.#over) return;
    const chunk = typeof data === "string" ? encoder.encode(data) : new Uint8Array(data);
    this.#worker.postMessage({ type: "input", data: chunk });
  }

  /** Gives the console's window another size, which the guest's programs
   * are told of. */
  resize(columns, rows) {
    if (!(columns >= 1 && columns <= 65535 && rows >= 1 && rows <= 65535)) throw new RangeError(`roomette: a console of ${columns} by ${rows}`);
    if (!this.#over) this.#worker.postMessage({ type: "resize", columns: Math.floor(columns), rows: Math.floor(rows) });
  }

  /**
   * Opens a stream to a TCP port of the guest's loopback, or with
   * {vsock: true} to a port that a program of the guest listens on with an
   * AF_VSOCK socket. What the guest sends is readable, a stream of
   * Uint8Arrays, which fails if the guest refuses or resets the stream.
   * Closing writable ends the page's direction, and the guest's goes on;
   * close ends both, as the guest's program does when it closes its end.
   * Each side waits for the other: the guest's program for readable to be
   * read, and a write for the guest to have room.
   */
  connect(port, { vsock = false } = {}) {
    if (!(Number.isInteger(port) && port > 0 && port < (vsock ? 2 ** 32 - 1 : 65536))) throw new RangeError(`roomette: port ${port}`);
    if (this.#over) throw new Error("roomette: the guest is over");
    const { port1, port2 } = new MessageChannel();
    this.#worker.postMessage({ type: "connect", port, vsock, flow: true }, [port2]);
    return this.#stream(port1, `port ${port} of the guest`);
  }

  /**
   * Takes the streams that the guest's programs open to a port of the
   * page: an AF_VSOCK stream to that port of the host (CID 2), as kwbox
   * vsock open PORT opens one. accept is called with each, a stream as
   * connect gives it. Until the page listens, and after close of what
   * this returns, the guest's program is refused.
   */
  listen(port, accept) {
    if (!(Number.isInteger(port) && port > 0 && port < 2 ** 32 - 1) || port === REPORT) throw new RangeError(`roomette: port ${port}`);
    if (typeof accept !== "function") throw new TypeError("roomette: listen takes a function for the streams");
    if (this.#over) throw new Error("roomette: the guest is over");
    if (this.#listeners.has(port)) throw new Error(`roomette: the page listens on port ${port} already`);
    this.#listeners.set(port, accept);
    this.#worker.postMessage({ type: "listen", port });
    return {
      close: () => {
        if (this.#listeners.get(port) !== accept) return;
        this.#listeners.delete(port);
        if (!this.#over) this.#worker.postMessage({ type: "unlisten", port });
      },
    };
  }

  /**
   * Has the service worker at serviceWorker (sw.js of this directory, or a
   * script that imports it) serve the guest's TCP ports as addresses of
   * the page's origin: port 8080 at port/8080/ of the service worker's
   * scope. It resolves once the service worker is active, with {scope,
   * url(port, path)}. One guest of a page is served at a time: the one
   * that asked last.
   */
  async serve({ serviceWorker = "sw.js", scope } = {}) {
    if (!("serviceWorker" in navigator)) throw new Error("roomette: this browser has no service workers here");
    const registration = await navigator.serviceWorker.register(absolute(serviceWorker), scope ? { scope: absolute(scope) } : undefined);
    // The newest, which takes over from one that was there before.
    const sw = registration.installing || registration.waiting || registration.active;
    if (sw.state !== "activated") {
      await new Promise((resolve, reject) => {
        sw.addEventListener("statechange", () => {
          if (sw.state === "activated") resolve();
          else if (sw.state === "redundant") reject(new Error("roomette: the service worker was replaced before it was active"));
        });
      });
    }
    attend();
    if (!this.#over) serving = this;
    return {
      scope: registration.scope,
      url: (port, path = "/") => new URL(`port/${port}${path.startsWith("/") ? path : "/" + path}`, registration.scope).href,
    };
  }

  // The service worker's stream to a port: sw.js asks every page for it,
  // and says whether its end keeps to the streams' flow (worker.js).
  relay(port, channel, flow) {
    this.#worker.postMessage({ type: "connect", port, vsock: false, flow }, [channel]);
  }

  // ask is the worker's answer to a question, or null once the guest is
  // over.
  #ask(type) {
    if (this.#over) return Promise.resolve(null);
    return new Promise((resolve) => {
      const id = this.#next++;
      this.#asked.set(id, resolve);
      this.#worker.postMessage({ type, id });
    });
  }

  /** What the translators did, by architecture, or null if the guest runs
   * on the interpreters alone. */
  async stats() {
    const json = await this.#ask("stats");
    return json ? JSON.parse(json) : null;
  }

  /** The guest's disks as they are now, which disks then is too: what
   * each takes of the browser's storage changes as the guest writes. */
  async usage() {
    const now = await this.#ask("disks");
    if (now) this.disks = now;
    return this.disks;
  }

  /**
   * Ends the guest where it is, as a machine whose power goes: its disks
   * keep what the guest had them flush, and are free for another guest
   * once this resolves. A guest that should end in its own order is told
   * so in its own terms: poweroff, typed at its shell.
   */
  async terminate() {
    if (!this.#stopped) {
      const acknowledged = new Promise((resolve) => (this.#stopped = resolve));
      if (!this.#over) this.#worker.postMessage({ type: "stop" });
      // A worker that no longer answers is ended all the same.
      if (!this.#over) await Promise.race([acknowledged, new Promise((resolve) => setTimeout(resolve, 2000))]);
      this.#end(null);
    }
    await this.exited;
  }
}

// The port of the host where the guest reports its own ports, which is
// not the page's to listen on (LOOPBACK_REPORT of worker.js).
const REPORT = 0x6b770001;

// The guest whose ports the page serves, and the page's ear for the
// service worker, which asks the pages of its origin for a stream to a
// port: {type: "roomette:connect", id, port, flow}. The page that has the
// guest answers with {type: "roomette:stream", id} and a MessagePort, and
// one that has none with {type: "roomette:none", id} (sw.js).
let serving = null;
let attending = false;
function attend() {
  if (attending) return;
  attending = true;
  navigator.serviceWorker.addEventListener("message", (e) => {
    const m = e.data;
    if (!m || m.type !== "roomette:connect" || !e.source) return;
    if (!serving) {
      e.source.postMessage({ type: "roomette:none", id: m.id });
      return;
    }
    const { port1, port2 } = new MessageChannel();
    e.source.postMessage({ type: "roomette:stream", id: m.id }, [port1]);
    serving.relay(m.port, port2, !!m.flow);
  });
  navigator.serviceWorker.startMessages();
}

// The disks that the origin's private file system has for guests, in its
// directory "roomette": what {opfs: name} names.
async function directory(create) {
  if (!navigator.storage?.getDirectory) throw new Error("roomette: this browser has no private file system (OPFS) here");
  const root = await navigator.storage.getDirectory();
  return root.getDirectoryHandle("roomette", { create });
}

export const disks = {
  /** The disks: {name, stored}, with the bytes that each takes. */
  async list() {
    let dir;
    try {
      dir = await directory(false);
    } catch (err) {
      if (err.name === "NotFoundError") return [];
      throw err;
    }
    const all = [];
    for await (const [name, handle] of dir.entries()) {
      if (handle.kind === "file") all.push({ name, stored: (await handle.getFile()).size });
    }
    return all.sort((a, b) => (a.name < b.name ? -1 : 1));
  },

  /** Removes a disk, which no guest may have open. */
  async remove(name) {
    try {
      await (await directory(false)).removeEntry(name);
    } catch (err) {
      if (err.name !== "NotFoundError") throw err;
    }
  },

  /**
   * Stores an image as the disk of a name, in place of what that disk
   * was: the bytes of a Blob, a Response, a stream or an address. A guest
   * has it as it is, {opfs: name}, and writes to it in place; it stays as
   * long as the image is.
   */
  async import(name, source) {
    if (typeof source === "string" || source instanceof URL) source = await fetch(absolute(source));
    if (source instanceof Response) {
      if (!source.ok) throw new Error(`${source.url}: ${source.status} ${source.statusText}`.trim());
      source = source.body;
    }
    if (source instanceof Blob) source = source.stream();
    if (!(source instanceof ReadableStream)) source = new Blob([source]).stream();
    const handle = await (await directory(true)).getFileHandle(name, { create: true });
    await source.pipeTo(await handle.createWritable());
  },

  /** Asks the browser to keep the origin's storage when space is short,
   * which it otherwise may not. */
  persist: () => navigator.storage.persist(),

  /** The origin's storage: {usage, quota} in bytes. */
  estimate: () => navigator.storage.estimate(),
};
