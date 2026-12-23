// What a guest's disks keep their blocks in. A disk reads and writes at
// once, on the worker's thread, so each is over something that the worker
// reaches without waiting:
//
//   - a file of the origin's private file system (OPFS), through its
//     FileSystemSyncAccessHandle, which only a worker has: a Store, which
//     takes space only for the blocks that the guest wrote, or the raw
//     image that the file is;
//   - a Blob or File, read with FileReaderSync: a read-only image;
//   - memory: an image whose changes last as long as the guest.
//
// Each has size in bytes, readOnly, read(buf, at), write(buf, at),
// flush(), discard(at, length), zero(at, length), close() and info().

const BLOCK = 4096;

// A Store is a disk in a file that takes space only for the blocks that
// the guest wrote, wherever on the disk they are. A browser has no sparse
// files to offer: it counts a file's whole length against the origin's
// quota, so an ext4 volume of 4 GiB, whose journal and groups are spread
// over the disk, cannot be a file as long as itself.
//
// The file is blocks of 4 KiB. The first is the header: the magic, the
// block size, the number of root blocks and the disk's capacity in bytes.
// The root follows, a number of 32 bits for each table block: where in the
// file that table block is. A table block has 1024 numbers, where in the
// file each of 1024 blocks of the disk is. Zero is nowhere: such a block
// reads as zeros. Table blocks and data blocks are wherever the file had
// room when they were first written.
//
// The guest's flush is where the tables reach the file. Until then the
// file has the tables of the last flush, which point at nothing that
// changed place since: a block that the guest discards is used again only
// after the flush that forgets it. A page that is closed while the guest
// runs therefore leaves the disk as the guest last flushed it, plus the
// writes to blocks that were there before: what a drive with a write cache
// keeps when its power fails.
//
// What the guest discards, the file gives back. Free blocks are used
// again, the lowest first, and the file ends where its last block in use
// does. Once more than SLACK blocks and an eighth of the file are free, a
// flush moves the file's last blocks into the free ones, at most MOVES of
// them, and the file is that much shorter: the blocks are copied first,
// then the tables that point at them are written, and only then is the
// file cut.
const MAGIC = "RMTDISK1";
const FAN = 1024;
// The least root: room to grow the disk to 64 GiB.
const ROOT_BLOCKS = 16;
const SLACK = 256;
const MOVES = 4096;

if (new Uint8Array(new Uint32Array([1]).buffer)[0] !== 1) throw new Error("roomette: this processor is big-endian");

const zeros = new Uint8Array(BLOCK);
const bytesOf = (words) => new Uint8Array(words.buffer, words.byteOffset, words.byteLength);

// all reads or writes the whole of buf at a place of file, and says how
// much of it the file had (a read) or took (a write).
function readAll(file, buf, at) {
  let n = 0;
  while (n < buf.length) {
    const k = file.read(buf.subarray(n), { at: at + n });
    if (!(k > 0)) break;
    n += k;
  }
  if (n < buf.length) buf.fill(0, n);
  return n;
}

function writeAll(file, buf, at) {
  for (let n = 0; n < buf.length;) {
    const k = file.write(buf.subarray(n), { at: at + n });
    if (!(k > 0)) throw new Error("the file took no more");
    n += k;
  }
}

export class Store {
  // is says whether file, a FileSystemSyncAccessHandle or what has its
  // read, write, truncate, getSize, flush and close, holds a Store.
  static is(file) {
    const head = new Uint8Array(8);
    return file.getSize() >= BLOCK && readAll(file, head, 0) === 8 && new TextDecoder().decode(head) === MAGIC;
  }

  // create makes file an empty disk of capacity bytes, which reads as
  // zeros.
  static create(file, capacity, options) {
    const blocks = Math.ceil(capacity / BLOCK);
    const root = Math.max(ROOT_BLOCKS, Math.ceil(blocks / (FAN * FAN)));
    if (!(capacity > 0) || blocks > 2 ** 32 - 1) throw new Error(`a disk of ${capacity} bytes`);
    const head = new Uint8Array((1 + root) * BLOCK);
    head.set(new TextEncoder().encode(MAGIC));
    const d = new DataView(head.buffer);
    d.setUint32(8, BLOCK, true);
    d.setUint32(12, root, true);
    d.setBigUint64(16, BigInt(blocks * BLOCK), true);
    file.truncate(0);
    writeAll(file, head, 0);
    return new Store(file, options);
  }

  // A Store of file, which holds one. With sync false a flush does not
  // wait for the drive. slack is how many blocks may be free before a
  // flush moves blocks to free them.
  constructor(file, { readOnly = false, sync = true, slack = SLACK } = {}) {
    const head = new Uint8Array(BLOCK);
    readAll(file, head, 0);
    const d = new DataView(head.buffer);
    if (new TextDecoder().decode(head.subarray(0, 8)) !== MAGIC || d.getUint32(8, true) !== BLOCK) {
      throw new Error("not a disk of this format");
    }
    const rootBlocks = d.getUint32(12, true);
    const size = Number(d.getBigUint64(16, true));
    let count = Math.floor(file.getSize() / BLOCK);
    if (rootBlocks < 1 || count < 1 + rootBlocks || size % BLOCK || size / BLOCK > rootBlocks * FAN * FAN) {
      throw new Error("a damaged header");
    }
    Object.assign(this, {
      file, readOnly, sync, slack, size, rootBlocks,
      root: new Uint32Array(rootBlocks * FAN), // where each table block is
      tables: [], // the table blocks that there are, by their index
      // What each block of the file in use is: the disk's block of that
      // number, or for -1 - i the table block i.
      owner: [],
      count, // the file's blocks that are in use, or free
      free: [], // those that are free, the highest first
      freed: [], // and those that are once the tables reach the file
      dirty: new Set(), // the table blocks that changed
      rootDirty: false,
      unsynced: false, // written since the last flush
      dropped: 0, // table entries that pointed nowhere, at the start
    });
    readAll(file, bytesOf(this.root), BLOCK);
    // What the tables point at is in use; the rest of the file is free.
    // An entry that points outside the file, or where another does, is
    // what a power failure may leave: its block reads as zeros.
    const used = new Uint8Array(count);
    used.fill(1, 0, 1 + rootBlocks);
    const take = (p, owner) => {
      if (p <= rootBlocks || p >= count || used[p]) return false;
      used[p] = 1;
      this.owner[p] = owner;
      return true;
    };
    for (let i = 0; i < this.root.length; i++) {
      if (this.root[i] === 0) continue;
      if (!take(this.root[i], -1 - i)) {
        this.root[i] = 0;
        this.dropped++;
        this.rootDirty = true;
        continue;
      }
      const table = new Uint32Array(FAN);
      readAll(file, bytesOf(table), this.root[i] * BLOCK);
      for (let k = 0; k < FAN; k++) {
        if (table[k] !== 0 && !take(table[k], i * FAN + k)) {
          table[k] = 0;
          this.dropped++;
          this.dirty.add(i);
        }
      }
      this.tables[i] = table;
    }
    while (this.count > 1 + rootBlocks && !used[this.count - 1]) this.count--;
    for (let p = this.count - 1; p > rootBlocks; p--) if (!used[p]) this.free.push(p);
    if (readOnly) {
      this.dirty.clear();
      this.rootDirty = false;
    } else if (this.count * BLOCK < file.getSize()) file.truncate(this.count * BLOCK);
  }

  // Whether no block of the disk was written.
  get empty() {
    return this.count === 1 + this.rootBlocks;
  }

  // stored is how long the file is, and free how much of it is blocks
  // that the next writes use. The file may end before count does: a new
  // table block is in it only from the next flush on.
  info() {
    return { format: "sparse", stored: this.file.getSize(), free: (this.free.length + this.freed.length) * BLOCK };
  }

  // grow gives the disk a capacity of size bytes, if that is more.
  grow(size) {
    size = Math.ceil(size / BLOCK) * BLOCK;
    if (size <= this.size) return;
    const most = this.rootBlocks * FAN * FAN * BLOCK;
    if (size > most) throw new Error(`it can grow to ${most} bytes, not to ${size}`);
    const head = new Uint8Array(8);
    new DataView(head.buffer).setBigUint64(0, BigInt(size), true);
    writeAll(this.file, head, 16);
    this.size = size;
    this.unsynced = true;
  }

  // lookup is where in the file block b of the disk is, or 0.
  lookup(b) {
    const table = this.tables[Math.floor(b / FAN)];
    return table ? table[b % FAN] : 0;
  }

  // map has block b of the disk be block p of the file, or nowhere (0).
  map(b, p) {
    const i = Math.floor(b / FAN);
    let table = this.tables[i];
    if (!table) {
      if (p === 0) return;
      table = this.tables[i] = new Uint32Array(FAN);
      this.root[i] = this.allocate();
      this.owner[this.root[i]] = -1 - i;
      this.rootDirty = true;
    }
    table[b % FAN] = p;
    if (p) this.owner[p] = b;
    this.dirty.add(i);
  }

  allocate() {
    return this.free.length ? this.free.pop() : this.count++;
  }

  read(buf, at) {
    for (let n = 0; n < buf.length;) {
      const b = Math.floor((at + n) / BLOCK), within = (at + n) % BLOCK;
      const p = this.lookup(b);
      // As many of the next blocks as follow this one in the file, or as
      // are nowhere too, in one read.
      let run = Math.min(BLOCK - within, buf.length - n);
      for (let k = 1; n + run < buf.length; k++) {
        const next = this.lookup(b + k);
        if (next !== (p ? p + k : 0)) break;
        run += Math.min(BLOCK, buf.length - n - run);
      }
      if (p) readAll(this.file, buf.subarray(n, n + run), p * BLOCK + within);
      else buf.fill(0, n, n + run);
      n += run;
    }
  }

  write(buf, at) {
    this.unsynced = true;
    for (let n = 0; n < buf.length;) {
      const b = Math.floor((at + n) / BLOCK), within = (at + n) % BLOCK;
      const part = Math.min(BLOCK - within, buf.length - n);
      let p = this.lookup(b);
      if (!p && part < BLOCK) {
        // Part of a block that is nowhere yet: the rest of it is zeros.
        const whole = new Uint8Array(BLOCK);
        whole.set(buf.subarray(n, n + part), within);
        this.place(b, whole);
        n += part;
        continue;
      }
      // Whole blocks from here on, as many as follow one another in the
      // file in one write: those that are there, and new ones, which
      // usually follow at the file's end.
      const fresh = [];
      if (!p) fresh.push(p = this.allocate());
      let run = part;
      for (let k = 1; buf.length - n - run >= BLOCK; k++) {
        let next = this.lookup(b + k);
        if (!next) {
          const top = this.free.length ? this.free[this.free.length - 1] : this.count;
          if (top !== p + k) break;
          fresh.push(next = this.allocate());
        }
        if (next !== p + k) break;
        run += BLOCK;
      }
      try {
        writeAll(this.file, buf.subarray(n, n + run), p * BLOCK + within);
      } catch (err) {
        this.release(fresh);
        throw err;
      }
      // The blocks of fresh are the last of the run that were nowhere, in
      // their order: they follow one another.
      for (const q of fresh) this.map(b + (q - p), q);
      n += run;
    }
  }

  // place writes whole, a block, as a new block of the file for block b of
  // the disk.
  place(b, whole) {
    const p = this.allocate();
    try {
      writeAll(this.file, whole, p * BLOCK);
    } catch (err) {
      this.release([p]);
      throw err;
    }
    this.map(b, p);
  }

  // release takes back blocks that allocate gave and nothing uses.
  release(ps) {
    for (const p of ps.reverse()) {
      if (p === this.count - 1) this.count--;
      else this.free.push(p);
    }
    this.free.sort((a, b) => b - a);
  }

  // discard forgets the whole blocks of a range, which read as zeros from
  // then on, and leaves the parts of blocks at its ends as they are.
  discard(at, length) {
    this.forget(at, length, false);
  }

  // zero has a range read as zeros.
  zero(at, length) {
    this.forget(at, length, true);
  }

  forget(at, length, zero) {
    const end = at + length;
    const first = Math.ceil(at / BLOCK), last = Math.floor(end / BLOCK);
    const wipe = (from, to) => {
      const p = this.lookup(Math.floor(from / BLOCK));
      if (zero && p && to > from) writeAll(this.file, zeros.subarray(0, to - from), p * BLOCK + from % BLOCK);
    };
    if (first > last) {
      // Within one block.
      wipe(at, end);
    } else {
      wipe(at, first * BLOCK);
      wipe(last * BLOCK, end);
    }
    for (let b = first; b < last;) {
      const i = Math.floor(b / FAN), table = this.tables[i];
      const stop = Math.min(last, (i + 1) * FAN);
      if (table) {
        for (; b < stop; b++) {
          const p = table[b % FAN];
          if (p === 0) continue;
          table[b % FAN] = 0;
          this.freed.push(p);
          this.dirty.add(i);
        }
      }
      b = stop;
    }
    this.unsynced = true;
  }

  // flush has the file hold the disk as it is now: the tables that
  // changed, then the root, and only then are the blocks that they no
  // longer point at free.
  flush() {
    if (this.readOnly) return;
    this.settle();
    if (this.freed.length) {
      this.free = this.free.concat(this.freed).sort((a, b) => b - a);
      this.freed = [];
      this.trim();
      if (this.free.length > Math.max(this.slack, this.count >> 3)) this.compact();
      if (this.count * BLOCK < this.file.getSize()) this.file.truncate(this.count * BLOCK);
    }
    if (this.unsynced) {
      this.unsynced = false;
      if (this.sync) this.file.flush();
    }
  }

  // settle writes the tables that changed, and then the root.
  settle() {
    for (const i of this.dirty) {
      const table = this.tables[i];
      if (table.some((p) => p !== 0)) writeAll(this.file, bytesOf(table), this.root[i] * BLOCK);
      else {
        // A table of nothing is not kept.
        this.freed.push(this.root[i]);
        this.root[i] = 0;
        this.tables[i] = undefined;
        this.rootDirty = true;
      }
      this.dirty.delete(i);
    }
    if (this.rootDirty) {
      writeAll(this.file, bytesOf(this.root), BLOCK);
      this.rootDirty = false;
    }
  }

  // trim has the file's blocks end where the last one in use does.
  trim() {
    let n = 0;
    while (n < this.free.length && this.free[n] === this.count - 1) {
      this.count--;
      n++;
    }
    if (n) this.free.splice(0, n);
  }

  // compact moves the file's last blocks into its free ones, which the
  // tables in the file do not point at. A data block is copied now, and
  // the table that has it then points at the copy; a table block is
  // written where it now is as one of the tables that changed. Until
  // those are written, and the root after them, the file's tables point
  // at the blocks as they were, which are all still there.
  compact() {
    const block = new Uint8Array(BLOCK);
    for (let moves = 0; moves < MOVES && this.free.length; moves++) {
      const from = this.count - 1, to = this.free.pop();
      const owner = this.owner[from];
      if (owner < 0) {
        this.root[-1 - owner] = to;
        this.rootDirty = true;
        this.dirty.add(-1 - owner);
      } else {
        readAll(this.file, block, from * BLOCK);
        writeAll(this.file, block, to * BLOCK);
        this.tables[Math.floor(owner / FAN)][owner % FAN] = to;
        this.dirty.add(Math.floor(owner / FAN));
      }
      this.owner[to] = owner;
      this.count--;
      this.trim();
    }
    this.unsynced = true;
    this.settle();
  }

  close() {
    try {
      this.flush();
    } finally {
      this.file.close();
    }
  }
}

// seed writes the kernel's template of an empty data disk to a store, as
// the Go host's Seed does to a file: ext4, labelled kwdata, which the
// kernel's /init mounts at /data and grows to its disk. template is the
// kernel's section roomette.datadisk: gzip of "KWSPARS1", the size, the
// block size, the number of blocks that are not zeros, their indices and
// the blocks.
export async function seed(store, template) {
  const stream = new Blob([template]).stream().pipeThrough(new DecompressionStream("gzip"));
  const all = new Uint8Array(await new Response(stream).arrayBuffer());
  const d = new DataView(all.buffer);
  if (all.length < 24 || new TextDecoder().decode(all.subarray(0, 8)) !== "KWSPARS1") throw new Error("invalid data disk template");
  const size = Number(d.getBigUint64(8, true)), block = d.getUint32(16, true), n = d.getUint32(20, true);
  if (block !== BLOCK || all.length !== 24 + n * (8 + block)) throw new Error("invalid data disk geometry");
  store.grow(size);
  for (let i = 0; i < n; i++) {
    const index = Number(d.getBigUint64(24 + 8 * i, true));
    if (index >= size / block) throw new Error(`invalid data disk block ${index}`);
    store.write(all.subarray(24 + 8 * n + i * block, 24 + 8 * n + (i + 1) * block), index * block);
  }
  store.flush();
  return size;
}

// A Raw is a disk that a file holds as it is: an image. It is as long as
// the file, less what is not a whole sector at its end.
class Raw {
  constructor(file, { readOnly = false, sync = true } = {}) {
    Object.assign(this, { file, readOnly, sync, size: Math.floor(file.getSize() / 512) * 512, unsynced: false });
  }
  info() {
    return { format: "raw", stored: this.file.getSize() };
  }
  read(buf, at) {
    readAll(this.file, buf, at);
  }
  write(buf, at) {
    this.unsynced = true;
    writeAll(this.file, buf, at);
  }
  // The file keeps its length, and what it has there.
  discard() {}
  zero(at, length) {
    this.unsynced = true;
    const chunk = new Uint8Array(Math.min(length, 1 << 20));
    for (let n = 0; n < length; n += chunk.length) writeAll(this.file, chunk.subarray(0, Math.min(chunk.length, length - n)), at + n);
  }
  flush() {
    if (!this.unsynced) return;
    this.unsynced = false;
    if (this.sync) this.file.flush();
  }
  close() {
    try {
      this.flush();
    } finally {
      this.file.close();
    }
  }
}

// An Image is a read-only disk that a Blob holds, such as a File that the
// user chose: the worker reads the parts that the guest asks for.
class Image {
  constructor(blob) {
    Object.assign(this, { blob, readOnly: true, size: Math.floor(blob.size / 512) * 512, reader: new FileReaderSync() });
  }
  info() {
    return { format: "raw", stored: 0 };
  }
  read(buf, at) {
    const part = new Uint8Array(this.reader.readAsArrayBuffer(this.blob.slice(at, at + buf.length)));
    buf.set(part);
    if (part.length < buf.length) buf.fill(0, part.length);
  }
  flush() {}
  close() {}
}

// A Volatile is a disk in the worker's memory: what the guest writes to it
// is gone with the guest.
class Volatile {
  constructor(data, { readOnly = false } = {}) {
    Object.assign(this, { data, readOnly, size: Math.floor(data.length / 512) * 512 });
  }
  info() {
    return { format: "raw", stored: 0 };
  }
  read(buf, at) {
    buf.set(this.data.subarray(at, at + buf.length));
  }
  write(buf, at) {
    this.data.set(buf, at);
  }
  discard() {}
  zero(at, length) {
    this.data.fill(0, at, at + length);
  }
  flush() {}
  close() {}
}

// The directory of the origin's private file system that has the disks.
export const DIRECTORY = "roomette";

// The kernel probes 32 virtio-mmio slots. The console, entropy and
// sockets each need one, including when the guest has many disks.
const MAX_DISKS = 32 - 3;

// Open in parallel, but number the disks and report errors in the order
// given. Wait for every open so a late success cannot leave a file locked.
export async function openDisks(wanted, template) {
  if (wanted.length > MAX_DISKS) {
    throw new RangeError(`${wanted.length} disks: the kernel has room for ${MAX_DISKS}`);
  }
  const results = await Promise.allSettled(wanted.map(async (d, i) => {
    const label = d.opfs ?? d.url ?? (d.blob ? d.blob.name || "a blob" : "memory");
    // Linux follows vdz with vdaa, vdab and vdac.
    const device = (i < 26 ? "vd" : "vda") + String.fromCharCode(97 + i % 26);
    try {
      return Object.assign(await open(d, template), { label, device });
    } catch (err) {
      throw Object.assign(new Error(`disk ${i} (${label}): ${err.message || err}`), { disk: i });
    }
  }));
  const failure = results.find((r) => r.status === "rejected");
  if (failure) {
    for (const r of results) {
      if (r.status === "fulfilled") {
        try { r.value.close(); } catch (err) { console.warn(err); }
      }
    }
    throw failure.reason;
  }
  return results.map((r) => r.value);
}

// open is the disk that a description asks for (see roomette.d.ts):
// {opfs, size, format, readOnly, sync}, {blob}, {url} or {data, readOnly}.
// template gives the kernel's data disk template.
export async function open(disk, template) {
  if (disk.blob) return new Image(disk.blob);
  if (disk.url) {
    const res = await fetch(disk.url);
    if (!res.ok) throw new Error(`${disk.url}: ${res.status} ${res.statusText}`.trim());
    return new Image(await res.blob());
  }
  if (disk.data) return new Volatile(disk.data, disk);
  if (!navigator.storage?.getDirectory) throw new Error("this browser has no private file system (OPFS) here");
  const root = await navigator.storage.getDirectory();
  const dir = await root.getDirectoryHandle(DIRECTORY, { create: true });
  let handle;
  try {
    handle = await dir.getFileHandle(disk.opfs, { create: !disk.readOnly });
  } catch (err) {
    throw new Error(err.name === "NotFoundError" ? "there is no such disk, and a read-only one is not made" : err.message);
  }
  if (!handle.createSyncAccessHandle) throw new Error("this browser has no synchronous access to its private file system");
  let file;
  try {
    file = await handle.createSyncAccessHandle(disk.readOnly ? { mode: "read-only" } : undefined);
  } catch (err) {
    throw new Error(err.name === "NoModificationAllowedError"
      ? "another page or guest has the disk open; one may use it at a time" : err.message);
  }
  try {
    const data = disk.format === "data";
    if (file.getSize() === 0) {
      // A new disk: the kernel's data disk, which is as large as its
      // template at least, or zeros.
      if (!data && !(disk.size > 0)) throw new Error("a new disk needs a size, or the format \"data\"");
      const store = Store.create(file, disk.size > 0 ? disk.size : BLOCK, disk);
      if (data) await seed(store, await template());
      store.flush();
      return store;
    }
    if (!Store.is(file)) return new Raw(file, disk);
    const store = new Store(file, disk);
    if (!store.readOnly) {
      // A data disk that the page closed while it was made.
      if (data && store.empty) await seed(store, await template());
      if (disk.size) store.grow(disk.size);
      store.flush();
    }
    return store;
  } catch (err) {
    file.close();
    throw err;
  }
}
