// The random numbers of host/entropy.js.

import assert from "node:assert/strict";
import { test } from "node:test";

import { fill } from "../host/entropy.js";

test("fill takes buffers of any size", () => {
  for (const size of [0, 1, 65536, 65537, 200000]) {
    const b = new Uint8Array(size);
    assert.equal(fill(b), b);
    // The last 32 bytes are all zero once in 2^256 times.
    if (size >= 32) assert.ok(b.subarray(-32).some((v) => v !== 0), `the end of ${size} bytes`);
  }
});
