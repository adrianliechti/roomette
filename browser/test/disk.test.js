// The Store of host/disk.js over a file in memory, against a disk that is
// simply an array: random reads, writes, discards, zeroes and flushes, the
// file opened again, and the file as a page that closes at any moment
// leaves it.
//
//	cd browser && node --test
import assert from "node:assert/strict";
import { test } from "node:test";
import { Store } from "../host/disk.js";

const BLOCK = 4096;

// A FileSystemSyncAccessHandle in memory, which fails where a quota would.
class File {
  constructor(bytes = new Uint8Array(0), quota = Infinity) {
    Object.assign(this, { bytes: bytes.slice(), length: bytes.length, quota, flushes: 0, closed: false, changed: null });
  }
  room(n) {
    if (n > this.quota) throw new Error("QuotaExceededError");
    if (n > this.bytes.length) {
      const next = new Uint8Array(Math.max(n, 2 * this.bytes.length));
      next.set(this.bytes.subarray(0, this.length));
      this.bytes = next;
    }
  }
  getSize() {
    return this.length;
  }
  truncate(n) {
    this.room(n);
    if (n < this.length) this.bytes.fill(0, n, this.length);
    this.length = n;
    if (this.changed) this.changed();
  }
  read(buf, { at }) {
    const part = this.bytes.subarray(Math.min(at, this.length), Math.min(at + buf.length, this.length));
    buf.set(part);
    return part.length;
  }
  write(buf, { at }) {
    this.room(at + buf.length);
    this.bytes.set(buf, at);
    this.length = Math.max(this.length, at + buf.length);
    if (this.changed) this.changed();
    return buf.length;
  }
  flush() {
    this.flushes++;
  }
  close() {
    this.closed = true;
  }
  snapshot() {
    return new File(this.bytes.subarray(0, this.length));
  }
}

// A generator of numbers that a seed repeats.
function random(seed) {
  let s = seed >>> 0;
  return (n) => {
    s = (Math.imul(s, 1664525) + 1013904223) >>> 0;
    return Math.floor((s / 2 ** 32) * n);
  };
}

function readDisk(store) {
  const all = new Uint8Array(store.size);
  // In pieces of odd sizes, so that reads cross blocks every way.
  for (let at = 0; at < all.length;) {
    const n = Math.min(all.length - at, 512 * (1 + (at / 512) % 37));
    store.read(all.subarray(at, at + n), at);
    at += n;
  }
  return all;
}

test("a new disk reads as zeros and takes little", () => {
  const file = new File();
  const store = Store.create(file, 1 << 30);
  assert.equal(store.size, 1 << 30);
  assert.ok(store.empty);
  const buf = new Uint8Array(3 * BLOCK).fill(7);
  store.read(buf, (1 << 30) - 3 * BLOCK);
  assert.ok(buf.every((v) => v === 0));
  assert.ok(file.getSize() <= 17 * BLOCK);
  assert.ok(Store.is(file));
  assert.ok(!Store.is(new File(new Uint8Array(2 * BLOCK))));
});

test("blocks far apart take the space of themselves", () => {
  const file = new File();
  const store = Store.create(file, 4 * 2 ** 30);
  const block = new Uint8Array(BLOCK);
  for (let i = 0; i < 100; i++) {
    block.fill(i + 1);
    store.write(block, i * 40 * 2 ** 20);
  }
  store.flush();
  // The header and the root, a hundred blocks, and a table for each: they
  // are 40 MiB apart, and a table is for 4 MiB.
  assert.equal(file.getSize(), (17 + 200) * BLOCK);
  assert.equal(store.info().stored, (17 + 200) * BLOCK);
  const again = new Store(file.snapshot());
  for (let i = 0; i < 100; i++) {
    again.read(block, i * 40 * 2 ** 20);
    assert.ok(block.every((v) => v === i + 1));
  }
  // Discarded, they give the space back.
  store.discard(0, store.size);
  store.flush();
  assert.equal(file.getSize(), 17 * BLOCK);
  assert.ok(new Store(file.snapshot()).empty);
});

test("the size is the file's, also before a flush writes a new table", () => {
  const file = new File();
  const store = Store.create(file, 16 * 1024 * BLOCK);
  store.write(new Uint8Array(BLOCK).fill(1), 0);
  store.flush();
  // The first block that the second table maps: the table has a place in
  // the file, behind the block's, and is written by the flush.
  store.write(new Uint8Array(BLOCK).fill(2), 1024 * BLOCK);
  assert.equal(store.info().stored, (17 + 2 + 1) * BLOCK);
  assert.equal(store.info().stored, file.getSize());
  store.flush();
  assert.equal(store.info().stored, (17 + 2 + 2) * BLOCK);
  assert.equal(store.info().stored, file.getSize());
});

test("the file gives back what is discarded in its middle", () => {
  const file = new File();
  const store = Store.create(file, 1 << 30);
  const data = new Uint8Array(4096 * BLOCK);
  for (let i = 0; i < data.length; i++) data[i] = (i * 7 + (i >> 12)) & 255;
  store.write(data, 0);
  store.flush();
  assert.equal(file.getSize(), (17 + 4096 + 4) * BLOCK);
  // The first 12 MiB go: the 4 MiB that stay are the file's last blocks.
  store.discard(0, 3072 * BLOCK);
  store.flush();
  assert.equal(file.getSize(), (17 + 1024 + 1) * BLOCK);
  assert.deepEqual(store.info(), { format: "sparse", stored: (17 + 1024 + 1) * BLOCK, free: 0 });
  for (const s of [store, new Store(file.snapshot())]) {
    const buf = new Uint8Array(4096 * BLOCK);
    s.read(buf, 0);
    assert.ok(buf.subarray(0, 3072 * BLOCK).every((v) => v === 0));
    assert.deepEqual(buf.subarray(3072 * BLOCK), data.subarray(3072 * BLOCK));
  }
  // A few free blocks are left for the next writes instead: the disk's
  // last blocks, which were moved to where the file begins.
  store.discard(3996 * BLOCK, 100 * BLOCK);
  store.flush();
  assert.deepEqual(store.info(), { format: "sparse", stored: (17 + 1024 + 1) * BLOCK, free: 100 * BLOCK });
  store.write(data.subarray(0, 100 * BLOCK), 0);
  store.flush();
  assert.deepEqual(store.info(), { format: "sparse", stored: (17 + 1024 + 1 + 1) * BLOCK, free: 0 });
});

test("a disk grows, as far as its root has room", () => {
  const file = new File();
  const store = Store.create(file, 1 << 20);
  store.grow(8 * 2 ** 30);
  assert.equal(store.size, 8 * 2 ** 30);
  const block = new Uint8Array(BLOCK).fill(9);
  store.write(block, 8 * 2 ** 30 - BLOCK);
  store.flush();
  const again = new Store(file.snapshot());
  assert.equal(again.size, 8 * 2 ** 30);
  again.read(block.fill(0), 8 * 2 ** 30 - BLOCK);
  assert.ok(block.every((v) => v === 9));
  assert.throws(() => store.grow(65 * 2 ** 30), /can grow/);
});

test("a write that the quota refuses leaves the disk as it was", () => {
  const file = new File(undefined, 40 * BLOCK);
  const store = Store.create(file, 1 << 30);
  const data = new Uint8Array(16 * BLOCK).fill(1);
  store.write(data, 0);
  assert.throws(() => store.write(data, 1 << 20), /Quota/);
  store.flush();
  const again = new Store(file.snapshot());
  const buf = new Uint8Array(16 * BLOCK);
  again.read(buf, 0);
  assert.deepEqual(buf, data);
  again.read(buf, 1 << 20);
  assert.ok(buf.every((v) => v === 0));
  // What it gave back, it has for the next write.
  file.quota = Infinity;
  store.write(data, 1 << 20);
  store.flush();
  assert.equal(file.getSize(), (17 + 32 + 1) * BLOCK);
});

for (const seed of [1, 2, 3, 4, 5, 6, 7, 8]) {
  test(`random operations, as an array does them (seed ${seed})`, () => {
    const rnd = random(seed);
    const size = (64 + rnd(4) * 1024 * 3) * BLOCK; // within one table, or over several
    const model = new Uint8Array(size);
    // Half of them move blocks as soon as a few are free.
    const options = seed % 2 ? { slack: 3 } : {};
    let file = new File();
    let store = Store.create(file, size, options);
    let moved = 0;
    // The disk as it was at the last flush, and each block's contents
    // since: what a page that closes now may leave of it.
    const blockOf = (all, b) => all.slice(b * BLOCK, (b + 1) * BLOCK);
    let flushed = model.slice();
    let since = new Map();
    const note = (at, length) => {
      for (let b = Math.floor(at / BLOCK); b * BLOCK < at + length; b++) {
        if (!since.has(b)) since.set(b, []);
        since.get(b).push(blockOf(model, b));
      }
    };
    // The page closes: the file as it is, without a flush.
    const closes = (when) => {
      const left = readDisk(new Store(file.snapshot()));
      for (let b = 0; b < size / BLOCK; b++) {
        const now = blockOf(left, b);
        const may = [blockOf(flushed, b), ...(since.get(b) || [])];
        assert.ok(may.some((v) => Buffer.compare(v, now) === 0), `${when}: block ${b} after the page closed`);
      }
    };
    const range = () => {
      // Sectors, mostly near the start, where ranges then overlap.
      const sectors = size / 512;
      const at = rnd(3) ? rnd(Math.min(sectors, 600)) : rnd(sectors);
      const n = Math.min(sectors - at, 1 + (rnd(4) ? rnd(40) : rnd(700)));
      return [at * 512, n * 512];
    };
    for (let step = 0; step < 1500; step++) {
      const op = rnd(100);
      const [at, length] = range();
      if (op < 45) {
        const data = new Uint8Array(length);
        for (let i = 0; i < length; i++) data[i] = rnd(255) + 1;
        store.write(data, at);
        model.set(data, at);
        note(at, length);
      } else if (op < 60) {
        const buf = new Uint8Array(length).fill(0xee);
        store.read(buf, at);
        assert.deepEqual(buf, model.subarray(at, at + length), `step ${step}: read ${at}+${length}`);
      } else if (op < 72) {
        store.zero(at, length);
        model.fill(0, at, at + length);
        note(at, length);
      } else if (op < 84) {
        // A discard forgets whole blocks, and those alone.
        const first = Math.ceil(at / BLOCK) * BLOCK, last = Math.floor((at + length) / BLOCK) * BLOCK;
        store.discard(at, length);
        if (last > first) {
          model.fill(0, first, last);
          note(first, last - first);
        }
      } else if (op < 92) {
        // Now and then the page closes within the flush, after any of
        // the first changes that it makes to the file.
        let changes = 0;
        if (rnd(4) === 0) file.changed = () => ++changes <= 12 && closes(`step ${step}, change ${changes} of the flush`);
        const count = store.count;
        store.flush();
        file.changed = null;
        if (store.count < count) moved++;
        flushed = model.slice();
        since = new Map();
      } else if (op < 96) {
        closes(`step ${step}`);
      } else {
        // The guest stops and starts again.
        store.close();
        assert.ok(file.closed);
        file = file.snapshot();
        store = new Store(file, options);
        assert.equal(store.dropped, 0);
        flushed = model.slice();
        since = new Map();
      }
      // The file has no more blocks than the disk's that are not zeros,
      // their tables, the header and the root.
      if (op >= 84 && op < 92) {
        let blocks = 0, tables = new Set();
        for (let b = 0; b < size / BLOCK; b++) {
          if (store.lookup(b)) {
            blocks++;
            tables.add(Math.floor(b / 1024));
          }
        }
        const { stored, free } = store.info();
        assert.equal(stored - free, (17 + blocks + tables.size) * BLOCK, `step ${step}: stored`);
        assert.equal(file.getSize(), stored);
        assert.ok(free / BLOCK <= Math.max(options.slack ?? 256, stored / BLOCK >> 3), `step ${step}: ${free / BLOCK} blocks free of ${stored / BLOCK}`);
      }
    }
    assert.deepEqual(readDisk(store), model);
    if (options.slack) assert.ok(moved > 0, "no flush moved blocks");
    store.close();
    assert.deepEqual(readDisk(new Store(file.snapshot(), { readOnly: true })), model);
  });
}

test("a table that points nowhere is dropped, not followed", () => {
  const file = new File();
  const store = Store.create(file, 1 << 30);
  const block = new Uint8Array(BLOCK).fill(5);
  store.write(block, 0);
  store.write(block, BLOCK);
  store.flush();
  // The first table block is the file's block 18, after the header, the
  // root and the first data block... wherever it is, its second entry now
  // points past the file's end, and its first where the table itself is.
  const root = new DataView(file.bytes.buffer).getUint32(BLOCK, true);
  const d = new DataView(file.bytes.buffer, root * BLOCK);
  d.setUint32(0, root, true);
  d.setUint32(4, 1 << 20, true);
  const again = new Store(file.snapshot());
  assert.equal(again.dropped, 2);
  again.read(block, 0);
  assert.ok(block.every((v) => v === 0));
});
