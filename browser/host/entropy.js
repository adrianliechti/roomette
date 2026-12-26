// Random numbers (virtio-rng, virtio 1.2, 5.4): the browser's, in every
// buffer that the driver has for them.

import { Device } from "./virtio.js";

// The most bytes that getRandomValues takes at a time.
const QUOTA = 64 * 1024;

// fill writes the browser's random numbers to b, and returns b.
export function fill(b) {
  for (let at = 0; at < b.length; at += QUOTA) {
    crypto.getRandomValues(b.subarray(at, at + QUOTA));
  }
  return b;
}

export class Entropy extends Device {
  constructor() {
    super(4, { queues: [64] });
  }
  kick() {
    const q = this.queues[0];
    let filled = false, chain;
    while (q && (chain = q.pop())) {
      let n = 0;
      for (const b of chain.in) {
        n += fill(b).length;
      }
      q.push(chain.head, n);
      filled = true;
    }
    if (filled && !q.quiet()) this.interrupt();
  }
}
