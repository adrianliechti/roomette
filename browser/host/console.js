// The console, hvc0: port 0 of a virtio-console device (virtio 1.2, 5.3),
// with a window of columns and rows (VIRTIO_CONSOLE_F_SIZE) that the host
// may change while the guest runs. The guest writes to the second queue;
// input goes to the buffers that the driver keeps ready on the first, once
// the guest runs its first program: the driver drops what comes before its
// port is set up, and a device with one port is not told when that is.
//
// Until the driver has the device, the kernel writes its messages to
// WASI's standard output, which the worker prints the same way.

import { Device, INT_CONFIG } from "./virtio.js";

const F_SIZE = 1n;

export class Console extends Device {
  // print takes what the guest writes, a Uint8Array of its own each time.
  constructor(print, columns = 80, rows = 24) {
    super(3, { features: F_SIZE, config: new Uint8Array(4), queues: [16, 16] });
    Object.assign(this, { print, input: [], open: false });
    this.size(columns, rows);
  }
  size(columns, rows) {
    const d = new DataView(this.config.buffer);
    d.setUint16(0, columns, true);
    d.setUint16(2, rows, true);
  }
  // The window has another size: the guest's programs are told (SIGWINCH).
  resize(columns, rows) {
    this.size(columns, rows);
    if (this.live) this.interrupt(INT_CONFIG);
  }
  // The guest runs its first program: input may go to it.
  begin() {
    if (this.open) return;
    this.open = true;
    this.deliver();
  }
  // What was typed, for the guest's programs to read.
  write(chunk) {
    if (!chunk.length) return;
    this.input.push(chunk);
    this.deliver();
  }
  kick(q) {
    const tx = this.queues[1];
    if (q === 1 && tx) {
      let chain, written = false;
      while ((chain = tx.pop())) {
        for (const b of chain.out) this.print(b.slice());
        tx.push(chain.head, 0);
        written = true;
      }
      if (written && !tx.quiet()) this.interrupt();
    }
    if (q === 0) this.deliver();
  }
  deliver() {
    const rx = this.open && this.live && this.queues[0];
    let delivered = false, chain;
    while (rx && this.input.length && (chain = rx.pop())) {
      let n = 0;
      for (const b of chain.in) {
        for (let at = 0; at < b.length && this.input.length;) {
          const take = this.input[0].subarray(0, b.length - at);
          b.set(take, at);
          at += take.length;
          n += take.length;
          if (take.length === this.input[0].length) this.input.shift();
          else this.input[0] = this.input[0].subarray(take.length);
        }
      }
      rx.push(chain.head, n);
      delivered = true;
    }
    if (delivered && !rx.quiet()) this.interrupt();
  }
}
