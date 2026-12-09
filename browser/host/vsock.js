// The guest's sockets (virtio-vsock, virtio 1.2, 5.10): streams between
// the worker and the guest's programs, as the Go host's vsock package has
// them. The host is CID 2 and the guest CID 3. A packet begins with a
// header of 44 bytes; the guest sends through the second queue, and the
// host through buffers that the guest keeps ready on the first. The third
// queue is for events, of which there are none.

import { Device, gather, size } from "./virtio.js";

const HOST = 2n;
const GUEST = 3n;
const HEADER = 44;
const OP_REQUEST = 1, OP_RESPONSE = 2, OP_RESET = 3, OP_SHUTDOWN = 4, OP_DATA = 5, OP_CREDIT_UPDATE = 6, OP_CREDIT_REQUEST = 7;
const SHUT_RECEIVE = 1, SHUT_SEND = 2;
// How much the guest may send that the host has not taken (buf_alloc).
const BUFFER = 1 << 20;

// A stream: write, end and close for the host's end, and for what the
// guest does with its own ondata, onend for the end of what it sends, and
// then one of onerror, for a stream that failed, and onclose, for one that
// the guest closed: the stream is gone.
//
// A stream paces neither side by itself: what the host writes waits here
// until the guest has room, and what the guest sends is taken as it comes.
// A reader that wants the guest to wait for it sets manual and says with
// took how much of what ondata gave it is gone: the guest then has at most
// BUFFER bytes on their way to it. A writer that wants to wait for the
// guest hears from onsent how much of what it wrote the guest has.
export class Stream {
  constructor(sockets, local, peer) {
    Object.assign(this, {
      sockets, local, peer,
      out: [], // what the host wrote that has not gone yet
      sent: 0, fwd: 0, told: 0, peerAlloc: 0, peerFwd: 0, peerShut: 0,
      open: false, dialing: false, ending: false, shut: false, closing: false, gone: false, ended: false,
      asked: false, crediting: false, queued: false,
      manual: false, held: 0, // what the guest sent that the host's reader still has to take
      ondata: () => {}, onend: () => {}, onerror: () => {}, onclose: () => {}, onsent: () => {},
    });
  }
  // The host's reader has n more of the bytes that the guest sent: the
  // guest may send as many again (manual).
  took(n) {
    if (this.gone || !(n > 0)) return;
    n = Math.min(n, this.held);
    this.held -= n;
    this.fwd = (this.fwd + n) >>> 0;
    this.sockets.room(this);
  }
  // Whether the chunk is on its way: not once the stream is closed, or
  // its guest reads no more.
  write(chunk) {
    if (this.gone || this.closing || this.ending || this.peerShut & SHUT_RECEIVE) return false;
    if (!chunk.length) return true;
    this.out.push(chunk);
    this.sockets.ready(this);
    return true;
  }
  // Ends the host's direction, once what was written went: the guest's
  // program reads the end of the stream, and may go on writing.
  end() {
    if (this.gone || this.closing || this.ending) return;
    this.ending = true;
    if (this.open) this.sockets.ready(this);
  }
  // Ends both directions, once what was written went. Nobody reads what
  // the guest still sends, so it is taken as it comes: a guest that waits
  // for room to write is one that does not read what was written.
  close() {
    if (this.gone || this.closing) return;
    this.closing = true;
    this.took(this.held);
    this.manual = false;
    if (this.open) this.sockets.ready(this);
    else if (this.dialing) this.sockets.reset(this);
  }
  credit() {
    const used = (this.sent - this.peerFwd) >>> 0;
    return used < this.peerAlloc ? this.peerAlloc - used : 0;
  }
  // Whether the stream has something for the guest besides data.
  parting() {
    return this.closing || (this.ending && !this.shut);
  }
  finish() {
    if (!this.ended) {
      this.ended = true;
      this.onend();
    }
  }
}

export class Sockets extends Device {
  constructor() {
    // The guest's context ID is the device's configuration.
    super(19, { config: new Uint8Array([Number(GUEST), 0, 0, 0, 0, 0, 0, 0]), queues: [128, 128, 16] });
    Object.assign(this, { conns: new Map(), listeners: new Map(), ctl: [], streams: [], next: 1 << 30, pumping: false });
  }
  key(local, peer) {
    return local + ":" + peer;
  }
  // A stream to a port of the guest. Whatever is written before the
  // guest answers goes once it has.
  dial(port) {
    const c = new Stream(this, this.next, port);
    this.next = this.next + 1 >= 2 ** 32 - 1 ? 1 << 30 : this.next + 1;
    c.dialing = true;
    this.conns.set(this.key(c.local, c.peer), c);
    this.control(c, OP_REQUEST);
    return c;
  }
  // Takes the streams that the guest opens to a port of the host.
  listen(port, accept) {
    this.listeners.set(port, accept);
  }
  // The port takes no more streams: the guest's next is refused. Those
  // that are open stay.
  unlisten(port) {
    this.listeners.delete(port);
  }
  // A packet without data for the guest.
  control(c, op, flags = 0) {
    this.ctl.push({ c, op, flags });
    this.pump();
  }
  reset(c) {
    this.drop(c);
    this.control(c, OP_RESET);
  }
  drop(c) {
    c.gone = true;
    this.conns.delete(this.key(c.local, c.peer));
  }
  // A stream with something to send waits for its turn, once.
  ready(c) {
    this.enqueue(c);
    this.pump();
  }
  enqueue(c) {
    if (!c.queued) {
      c.queued = true;
      this.streams.push(c);
    }
  }
  // The driver added buffers to a queue: the guest sent packets, or has
  // room for the host's.
  kick(q) {
    if (q === 1) this.receive();
    this.pump();
  }
  // The driver reset the device, or the guest is over: the streams are
  // gone.
  stopped(why = "the guest's sockets were reset") {
    for (const c of this.conns.values()) {
      c.gone = true;
      c.onerror(why);
    }
    this.conns.clear();
    this.ctl = [];
    this.streams = [];
  }
  receive() {
    const tx = this.live && this.queues[1];
    let taken = false, chain;
    while (tx && (chain = tx.pop())) {
      this.packet(gather(chain.out));
      tx.push(chain.head, 0);
      taken = true;
    }
    if (taken && !tx.quiet()) this.interrupt();
  }
  packet(b) {
    if (b.length < HEADER) return;
    const d = new DataView(b.buffer, b.byteOffset, b.length);
    const h = {
      srcCID: d.getBigUint64(0, true), dstCID: d.getBigUint64(8, true),
      srcPort: d.getUint32(16, true), dstPort: d.getUint32(20, true),
      len: d.getUint32(24, true), type: d.getUint16(28, true), op: d.getUint16(30, true),
      flags: d.getUint32(32, true), bufAlloc: d.getUint32(36, true), fwdCnt: d.getUint32(40, true),
    };
    if (h.len > b.length - HEADER) return;
    // The address of a packet without a stream, for its reset.
    const stranger = { local: h.dstPort, peer: h.srcPort, fwd: 0, gone: true };
    if (h.dstCID !== HOST || h.type !== 1) {
      if (h.op !== OP_RESET) this.control(stranger, OP_RESET);
      return;
    }
    let c = this.conns.get(this.key(h.dstPort, h.srcPort));
    if (!c) {
      const accept = this.listeners.get(h.dstPort);
      if (h.op !== OP_REQUEST || !accept) {
        if (h.op !== OP_RESET) this.control(stranger, OP_RESET);
        return;
      }
      c = new Stream(this, h.dstPort, h.srcPort);
      c.open = true;
      c.peerAlloc = h.bufAlloc;
      c.peerFwd = h.fwdCnt;
      this.conns.set(this.key(c.local, c.peer), c);
      this.control(c, OP_RESPONSE);
      accept(c);
      return;
    }
    c.peerAlloc = h.bufAlloc;
    c.peerFwd = h.fwdCnt;
    switch (h.op) {
      case OP_RESPONSE:
        if (!c.dialing || c.open) return this.fail(c, "the guest answered twice");
        c.open = true;
        break;
      case OP_DATA:
        if (!c.open) return this.fail(c, "the guest sent data before it answered");
        // The host has what the guest sent: at once, or when its reader
        // says so (took).
        if (c.manual) c.held += h.len;
        else c.fwd = (c.fwd + h.len) >>> 0;
        if (h.len) c.ondata(b.slice(HEADER, HEADER + h.len));
        this.room(c);
        break;
      case OP_CREDIT_UPDATE:
        break;
      case OP_CREDIT_REQUEST:
        this.control(c, OP_CREDIT_UPDATE);
        break;
      case OP_SHUTDOWN:
        c.peerShut |= h.flags & (SHUT_RECEIVE | SHUT_SEND);
        // What the guest reads no more is as good as sent.
        if (c.peerShut & SHUT_RECEIVE && c.out.length) {
          const left = size(c.out);
          c.out = [];
          c.onsent(left);
        }
        if (c.peerShut & SHUT_SEND) c.finish();
        // The guest closed the stream and waits to hear that the host knows.
        if (c.peerShut === (SHUT_RECEIVE | SHUT_SEND)) this.reset(c);
        break;
      case OP_RESET:
        this.drop(c);
        if (c.dialing && !c.open) return c.onerror("refused");
        if (!c.closing && !c.ended) return c.onerror("reset");
        c.finish();
        break;
      default:
        return this.fail(c, "unknown operation " + h.op);
    }
    // The guest closed the stream; or a writer that waited for the guest,
    // or for room, has its turn again.
    if (c.gone) c.onclose();
    else if (c.out.length || c.parting()) this.ready(c);
  }
  fail(c, why) {
    this.reset(c);
    c.onerror(why);
  }
  // The guest hears of the room in every packet that the host sends it,
  // and in one of its own once it could be short.
  room(c) {
    if (!c.crediting && !c.gone && ((c.fwd - c.told) >>> 0) >= BUFFER / 4) {
      c.crediting = true;
      this.control(c, OP_CREDIT_UPDATE);
    }
  }
  // Fills the guest's receive buffers: the packets without data first,
  // then the streams' data in turn, a buffer each. The used ring has them
  // in the order they are made, so one pump runs at a time; what is queued
  // while it runs, it sends too.
  pump() {
    const rx = this.live && this.queues[0];
    if (!rx || this.pumping) return;
    this.pumping = true;
    try {
      this.fill(rx);
    } finally {
      this.pumping = false;
    }
  }
  fill(rx) {
    let filled = false;
    for (;;) {
      // What goes next, before a buffer is taken for it.
      let c = null;
      if (!this.ctl.length) {
        while (this.streams.length) {
          const s = this.streams[0];
          if (!s.gone && s.open && ((s.out.length && s.credit() > 0) || (!s.out.length && s.parting()))) {
            c = s;
            break;
          }
          this.streams.shift();
          s.queued = false;
          // No room at the guest's end: it says when its reader made some,
          // and asking once is for a guest that does not.
          if (!s.gone && s.open && s.out.length && !s.asked) {
            s.asked = true;
            this.ctl.push({ c: s, op: OP_CREDIT_REQUEST, flags: 0 });
          }
        }
        if (!c && !this.ctl.length) break;
      }
      const chain = rx.pop();
      if (!chain) break;
      const room = size(chain.in);
      if (room < HEADER) {
        rx.push(chain.head, 0);
        continue;
      }
      let packet;
      if (this.ctl.length) {
        const p = this.ctl.shift();
        packet = this.header(p.c, p.op, p.flags, 0);
      } else {
        this.streams.shift();
        c.queued = false;
        if (c.out.length) {
          const n = Math.min(room - HEADER, c.credit(), size(c.out));
          packet = new Uint8Array(HEADER + n);
          packet.set(this.header(c, OP_DATA, 0, n));
          for (let at = HEADER; at < packet.length;) {
            const take = c.out[0].subarray(0, packet.length - at);
            packet.set(take, at);
            at += take.length;
            if (take.length === c.out[0].length) c.out.shift();
            else c.out[0] = c.out[0].subarray(take.length);
          }
          c.sent = (c.sent + n) >>> 0;
          c.asked = false;
          // The other streams have their turn before the rest goes. Not
          // pump again from here: the packets go in the order they are
          // made.
          if (c.out.length || c.parting()) this.enqueue(c);
          c.onsent(n);
        } else if (c.closing) {
          // Closed, after all that was written: the guest answers with a
          // reset, for a stream that is no longer here.
          packet = this.header(c, OP_SHUTDOWN, SHUT_RECEIVE | SHUT_SEND, 0);
          this.drop(c);
        } else {
          // The host's direction ended; the guest's goes on.
          packet = this.header(c, OP_SHUTDOWN, SHUT_SEND, 0);
          c.shut = true;
        }
      }
      let at = 0;
      for (const b of chain.in) {
        if (at >= packet.length) break;
        const take = packet.subarray(at, at + b.length);
        b.set(take);
        at += take.length;
      }
      rx.push(chain.head, packet.length);
      filled = true;
    }
    if (filled && !rx.quiet()) this.interrupt();
  }
  // A packet's header, with what every packet of the stream has: its ends,
  // and how much the host took of the guest's data.
  header(c, op, flags, len) {
    const h = new Uint8Array(HEADER);
    const d = new DataView(h.buffer);
    d.setBigUint64(0, HOST, true);
    d.setBigUint64(8, GUEST, true);
    d.setUint32(16, c.local, true);
    d.setUint32(20, c.peer, true);
    d.setUint32(24, len, true);
    d.setUint16(28, 1, true); // a stream
    d.setUint16(30, op, true);
    d.setUint32(32, flags, true);
    d.setUint32(36, BUFFER, true);
    d.setUint32(40, c.fwd, true);
    c.told = c.fwd;
    if (op === OP_CREDIT_UPDATE) c.crediting = false;
    return h;
  }
}
