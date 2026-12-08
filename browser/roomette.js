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
    this.#done(code);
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
   * close ends both.
   */
  connect(port, { vsock = false } = {}) {
    if (!(Number.isInteger(port) && port > 0 && port < (vsock ? 2 ** 32 - 1 : 65536))) throw new RangeError(`roomette: port ${port}`);
    if (this.#over) throw new Error("roomette: the guest is over");
    const { port1, port2 } = new MessageChannel();
    let closed = false;
    const close = () => {
      if (closed) return;
      closed = true;
      port1.postMessage({ type: "close" });
      port1.close();
    };
    const readable = new ReadableStream({
      start(controller) {
        port1.onmessage = (e) => {
          const m = e.data;
          if (closed) return;
          if (m.type === "data") controller.enqueue(new Uint8Array(m.data));
          else if (m.type === "end") controller.close();
          else if (m.type === "error") {
            controller.error(new Error(`roomette: port ${port} of the guest: ${m.message}`));
            close();
          }
        };
      },
      cancel: close,
    });
    const writable = new WritableStream({
      write(chunk) {
        if (closed) throw new Error("roomette: the stream is closed");
        const data = typeof chunk === "string" ? encoder.encode(chunk) : new Uint8Array(chunk);
        port1.postMessage({ type: "data", data }, [data.buffer]);
      },
      close() {
        if (!closed) port1.postMessage({ type: "end" });
      },
      abort: close,
    });
    this.#worker.postMessage({ type: "connect", port, vsock }, [port2]);
    return { readable, writable, close };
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
    listen();
    if (!this.#over) serving = this;
    return {
      scope: registration.scope,
      url: (port, path = "/") => new URL(`port/${port}${path.startsWith("/") ? path : "/" + path}`, registration.scope).href,
    };
  }

  // The service worker's stream to a port: sw.js asks every page for it.
  relay(port, channel) {
    this.#worker.postMessage({ type: "connect", port, vsock: false }, [channel]);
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

// The guest whose ports the page serves, and the page's ear for the
// service worker, which asks the pages of its origin for a stream to a
// port: {type: "roomette:connect", id, port}. The page that has the guest
// answers with {type: "roomette:stream", id} and a MessagePort, and one
// that has none with {type: "roomette:none", id} (sw.js).
let serving = null;
let listening = false;
function listen() {
  if (listening) return;
  listening = true;
  navigator.serviceWorker.addEventListener("message", (e) => {
    const m = e.data;
    if (!m || m.type !== "roomette:connect" || !e.source) return;
    if (!serving) {
      e.source.postMessage({ type: "roomette:none", id: m.id });
      return;
    }
    const { port1, port2 } = new MessageChannel();
    e.source.postMessage({ type: "roomette:stream", id: m.id }, [port1]);
    serving.relay(m.port, port2);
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
