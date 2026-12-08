// Random numbers (virtio-rng, virtio 1.2, 5.4): the browser's, in every
// buffer that the driver has for them.

import { Device } from "./virtio.js";

// fill writes the browser's random numbers to b; getRandomValues takes
// 64 KiB at most at a time.
export function fill(b) {
  for (let at = 0; at < b.length; at += 65536) crypto.getRandomValues(b.subarray(at, at + 65536));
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
        fill(b);
        n += b.length;
      }
      q.push(chain.head, n);
      filled = true;
    }
    if (filled && !q.quiet()) this.interrupt();
  }
}
