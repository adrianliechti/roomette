// Roomette in a web page: the types of roomette.js. README.md describes
// the SDK.

/** WebAssembly, or files, where a guest takes them from: an address (which
 * is relative to the page), bytes, a Blob or a Response. */
export type Source = string | URL | BufferSource | Blob | Response;

/**
 * A disk in the origin's private file system (OPFS), which lasts: the file
 * `name` of its directory "roomette". One guest may have it at a time.
 *
 * A disk that is not there is made: with format "data" as the kernel's
 * data disk, ext4 with the label kwdata, which the kernel's /init mounts
 * at /data and grows to the disk's size; else as a disk of `size` bytes
 * that reads as zeros. Either takes space only for the blocks that the
 * guest wrote, and gives back what the guest discards.
 *
 * A disk that `disks.import` stored is the image that it is.
 */
export interface StoredDisk {
  opfs: string;
  /** The disk's size in bytes: for a new disk, 4 GiB with format "data"
   * if not given; a disk that is there grows to it, to 64 GiB at most, and
   * is never made smaller. An imported image is as large as it is. */
  size?: number;
  format?: "data";
  /** The guest cannot write to the disk, which is not made if it is not
   * there. */
  readOnly?: boolean;
  /** With false, a flush of the guest's does not wait for the drive: what
   * the guest wrote outlasts the page and the browser, but not a power
   * failure. */
  sync?: boolean;
}

/** A read-only disk that is an image in a Blob, such as a File that the
 * user chose. The worker reads the parts that the guest asks for. */
export interface BlobDisk {
  blob: Blob;
}

/** A read-only disk that is an image at an address, which is fetched when
 * the guest starts. */
export interface FetchedDisk {
  url: string | URL;
}

/** A disk in memory that begins as an image: what the guest writes to it
 * is gone with the guest. The bytes are copied. */
export interface MemoryDisk {
  data: BufferSource | Blob | Response;
  readOnly?: boolean;
}

export type Disk = StoredDisk | BlobDisk | FetchedDisk | MemoryDisk;

export interface Options {
  /** The kernel: Roomette's 32-bit bundle. roomette.wasm beside
   * roomette.js if not given. */
  kernel?: Source | WebAssembly.Module;
  /** The guest CPU, github.com/adrianliechti/roomette/browser/cpu built
   * for js/wasm. cpu.wasm beside roomette.js if not given. */
  cpu?: Source | WebAssembly.Module;
  /** Go's loader for the guest CPU: wasm_exec.js beside roomette.js. */
  loader?: string | URL;
  /** The host: worker.js beside roomette.js, a module worker of the
   * page's origin. */
  worker?: string | URL;
  /** The guest's memory in MiB, from 64 to 3968: 256 if not given. The
   * tab takes about twice as much. */
  memory?: number;
  /** The kernel's command line, in place of the kernel's own. */
  cmdline?: string;
  /** More for the kernel's command line, after the rest. */
  append?: string;
  /**
   * Files for the kernel's initramfs, by their paths in it, each
   * executable; a name that ends in a slash is a directory. One named
   * init is the guest's first program in place of the kernel's own, which
   * starts the base shell, or a distribution from a disk labelled kwroot.
   */
  files?: Record<string, string | BufferSource | Blob | Response | null> | Map<string, string | BufferSource | Blob | Response | null>;
  /** Archives (cpio, newc) for the initramfs, after the kernel's own. */
  archives?: Source[];
  /** Up to 29 disks, from /dev/vda through /dev/vdz and /dev/vdaa through /dev/vdac. */
  disks?: Disk[];
  /** The console's window: 80 columns and 24 rows if not given. */
  columns?: number;
  rows?: number;
  /** false for the interpreters alone, and "timed" to have the
   * translators measure their times for stats. */
  jit?: boolean | "timed";
  /** Switches of the translators, for measuring them. */
  translator?: { hot?: number; spec?: number; loops?: boolean; follow?: boolean; chain?: boolean };
}

/** A disk of a guest that runs. */
export interface DiskInfo {
  /** The disk's name in the guest's /dev: "vda". */
  device: string;
  /** The disk's name in OPFS, its address, its file's name, or "memory". */
  name: string;
  /** The disk's size in bytes. */
  size: number;
  readOnly: boolean;
  /** "sparse" for a disk that takes space only for what was written. */
  format: "sparse" | "raw";
  /** How many bytes the disk's file takes of the origin's storage. */
  stored: number;
  /** How many of those are free blocks, which the next writes use. */
  free?: number;
}

/** A stream between the page and a program of the guest. Each side waits
 * for the other: the guest's program sends on as readable is read, and a
 * write to writable takes as long as the guest needs to have room. */
export interface Connection {
  /** What the guest sends. It fails if the guest refuses or resets the
   * stream, or is over. */
  readable: ReadableStream<Uint8Array>;
  /** What the page sends. Closing it ends the page's direction: the
   * guest's program reads the end, and may go on writing. A write fails
   * once the stream is closed, by the page or by the guest's program. */
  writable: WritableStream<Uint8Array | ArrayBuffer | string>;
  /** Ends both directions: readable ends, and the guest's program reads
   * the end of what was written. */
  close(): void;
}

/** A port of the page that the guest's programs open streams to. */
export interface Listener {
  /** The page takes no more streams: the guest's next is refused. Those
   * that are open stay. */
  close(): void;
}

/** The guest's ports as addresses, once a service worker serves them. */
export interface Served {
  /** The service worker's scope. */
  scope: string;
  /** The address of a port of the guest: port/8080/ of the scope, and a
   * path of the guest's server after it. */
  url(port: number, path?: string): string;
}

/** An error that kept a guest from starting, or stopped it. */
export interface MachineError extends Error {
  /** The index of the disk that is why, if one is. */
  disk?: number;
}

interface MachineEvents {
  /** What the console printed. Output from before the first listener is
   * kept for it, up to 1 MiB. */
  output: MessageEvent<Uint8Array>;
  /** The TCP ports that the guest's programs listen on changed. */
  ports: MessageEvent<number[]>;
  /** The guest powered off (0), halted (1), restarted (2), or its kernel
   * panicked (253). */
  exit: MessageEvent<number>;
  /** The guest stopped for another reason. */
  error: MessageEvent<MachineError>;
}

/** A guest that runs. */
export class Machine extends EventTarget {
  private constructor();
  /** The TCP ports that the guest's programs listen on. */
  readonly ports: number[];
  /** The UDP ports that they are bound to. */
  readonly udpPorts: number[];
  /** The guest's disks as they were when it started, or when usage was
   * last asked for. */
  readonly disks: DiskInfo[];
  /** The guest's memory in MiB. */
  readonly memory: number;
  /** Whether the guest's code runs translated to WebAssembly. */
  readonly translated: boolean;
  /** Resolves when the guest is over: with its exit code, or with null if
   * it was terminated or stopped by an error. */
  readonly exited: Promise<number | null>;

  /** Types text or bytes at the console. */
  write(data: string | BufferSource): void;
  /** Gives the console's window another size. */
  resize(columns: number, rows: number): void;
  /** Opens a stream to a TCP port of the guest's loopback, or with vsock
   * to a port that a program of the guest listens on with an AF_VSOCK
   * socket. */
  connect(port: number, options?: { vsock?: boolean }): Connection;
  /**
   * Takes the streams that the guest's programs open to a port of the
   * page: an AF_VSOCK stream to that port of the host (CID 2), as kwbox
   * vsock open PORT opens one. Until the page listens, the guest's
   * program is refused.
   */
  listen(port: number, accept: (stream: Connection) => void): Listener;
  /**
   * Has a service worker serve the guest's TCP ports as addresses of the
   * page's origin. serviceWorker is sw.js of the SDK or a script that
   * imports it, at an address whose directory covers the page: "sw.js"
   * beside the page if not given.
   */
  serve(options?: { serviceWorker?: string | URL; scope?: string | URL }): Promise<Served>;
  /** The guest's disks as they are now. */
  usage(): Promise<DiskInfo[]>;
  /** What the translators did, by architecture, or null if the guest runs
   * on the interpreters alone. */
  stats(): Promise<Record<string, unknown> | null>;
  /** Ends the guest where it is, as a machine whose power goes; its disks
   * keep what it had them flush, and are free once this resolves. */
  terminate(): Promise<void>;

  addEventListener<K extends keyof MachineEvents>(type: K, listener: (event: MachineEvents[K]) => void, options?: boolean | AddEventListenerOptions): void;
  addEventListener(type: string, listener: EventListenerOrEventListenerObject | null, options?: boolean | AddEventListenerOptions): void;
  removeEventListener<K extends keyof MachineEvents>(type: K, listener: (event: MachineEvents[K]) => void, options?: boolean | EventListenerOptions): void;
  removeEventListener(type: string, listener: EventListenerOrEventListenerObject | null, options?: boolean | EventListenerOptions): void;
}

/** Starts a guest, and resolves once its kernel runs. It rejects, with a
 * MachineError, if the guest cannot start. */
export function boot(options?: Options): Promise<Machine>;

/** The disks that the origin's private file system has for guests: what
 * `{ opfs: name }` names. */
export const disks: {
  /** The disks, with the bytes that each takes. */
  list(): Promise<{ name: string; stored: number }[]>;
  /** Removes a disk, which no guest may have open. */
  remove(name: string): Promise<void>;
  /** Stores an image as the disk of a name, in place of what that disk
   * was. A guest writes to it in place; it stays as large as the image. */
  import(name: string, source: Source | ReadableStream<Uint8Array>): Promise<void>;
  /** Asks the browser to keep the origin's storage when space is short. */
  persist(): Promise<boolean>;
  /** The origin's storage: usage and quota in bytes. */
  estimate(): Promise<StorageEstimate>;
};
