import assert from "node:assert/strict";
import { test } from "node:test";
import { Block } from "../host/blk.js";
import { openDisks } from "../host/disk.js";

test("the last disk leaves slots for entropy and vsock", async () => {
  const specs = Array.from({ length: 29 }, () => ({ data: new Uint8Array(512) }));
  const disks = await openDisks(specs);
  assert.equal(disks[0].device, "vda");
  assert.deepEqual(disks.slice(25).map((d) => d.device), ["vdz", "vdaa", "vdab", "vdac"]);
  await assert.rejects(openDisks([...specs, { opfs: "extra" }]), /30 disks.*29/);
});

test("concurrent opens keep disk order and close late successes on failure", async (t) => {
  const pending = new Map(), closed = [];
  const dir = {
    getDirectoryHandle: async () => dir,
    getFileHandle: async (name) => ({
      createSyncAccessHandle: () => new Promise((resolve, reject) => pending.set(name, {
        open: () => resolve({ getSize: () => 512, close: () => closed.push(name) }),
        reject,
      })),
    }),
  };
  const old = Object.getOwnPropertyDescriptor(globalThis, "navigator");
  Object.defineProperty(globalThis, "navigator", { configurable: true, value: { storage: { getDirectory: async () => dir } } });
  t.after(() => {
    if (old) Object.defineProperty(globalThis, "navigator", old);
    else delete globalThis.navigator;
  });
  const specs = ["a", "b", "c"].map((opfs) => ({ opfs }));
  const first = openDisks(specs);
  await new Promise(setImmediate);
  assert.equal(pending.size, 3);
  for (const key of ["c", "b", "a"]) pending.get(key).open();
  const disks = await first;
  assert.deepEqual(disks.map((d) => d.label), ["a", "b", "c"]);
  disks.forEach((d) => d.close());
  closed.length = 0;
  pending.clear();
  const second = openDisks(specs);
  await new Promise(setImmediate);
  pending.get("b").reject(new Error("second"));
  pending.get("a").reject(new Error("first"));
  pending.get("c").open();
  await assert.rejects(second, { disk: 0, message: /disk 0 \(a\): first/ });
  assert.deepEqual(closed, ["c"]);
});

test("fragmented requests batch file calls, including across a buffer boundary", () => {
  const bytes = new Uint8Array(2 << 20), reads = [], writes = [];
  const dev = new Block({
    size: bytes.length,
    read(b, at) { reads.push([at, b.length]); b.set(bytes.subarray(at, at + b.length)); },
    write(b, at) { writes.push([at, b.length]); bytes.set(b, at); },
  }, 0);
  const batch = 512 << 10;
  const input = Uint8Array.from({ length: batch + 4096 }, (_, i) => (i * 13 + (i >> 8)) % 251);
  const parts = [input.slice(0, 511), new Uint8Array(), input.slice(511)];
  dev.request(1, 1, parts, []);
  assert.deepEqual(writes, [[512, batch], [512 + batch, 4096]]);
  assert.deepEqual(bytes.subarray(512, 512 + input.length), input);
  const into = [new Uint8Array(batch + 1), new Uint8Array(4095)];
  assert.equal(dev.request(0, 1, [], into), input.length);
  assert.deepEqual(reads, writes);
  assert.deepEqual(into[0], input.subarray(0, batch + 1));
  assert.deepEqual(into[1], input.subarray(batch + 1));
});

test("contiguous pages use a direct view and errors reach the status byte", () => {
  const ram = new Uint8Array(1025), header = new Uint8Array(16);
  let calls = 0, failure;
  const dev = new Block({
    size: 1024,
    read(b, at) {
      calls++;
      assert.equal(b.buffer, ram.buffer);
      assert.equal(at, 0);
      b.fill(42);
    },
    write() { throw new Error("full"); },
  }, 0, (e) => { failure = e; });
  const parts = [ram.subarray(0, 512), ram.subarray(512, 1024)], status = ram.subarray(1024);
  assert.equal(dev.serve({ out: [header], in: [...parts, status] }), 1025);
  assert.equal(calls, 1);
  assert.ok(ram.subarray(0, 1024).every((b) => b === 42));
  assert.equal(status[0], 0);
  header[0] = 1;
  assert.equal(dev.serve({ out: [header, parts[0].slice(), parts[1]], in: [status] }), 1);
  assert.equal(status[0], 1);
  assert.equal(failure.message, "full");
});
