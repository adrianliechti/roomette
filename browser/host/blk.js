// A guest's disks are virtio-blk devices (virtio 1.2, 5.2), which the
// kernel's stock driver serves as /dev/vda, /dev/vdb and so on, as the Go
// host's blk.go has them. A request is a header, the data, and a byte for
// how it ended. What a disk keeps its blocks in (disk.js) answers at once,
// so a request ends where the driver sends it.

import { Device, size } from "./virtio.js";

const IN = 0; // read
const OUT = 1; // write
const FLUSH = 4; // have what was written reach the disk
const GET_ID = 8; // the disk's serial number
const DISCARD = 11; // forget ranges
const WRITE_ZEROES = 13; // have ranges read as zeros

const OK = 0, IO_ERROR = 1, UNSUPPORTED = 2;

const F_SEG_MAX = 1n << 2n; // config.seg_max is valid
const F_READ_ONLY = 1n << 5n;
const F_FLUSH = 1n << 9n; // writes are cached until a flush
const F_DISCARD = 1n << 13n;
const F_WRITE_ZEROES = 1n << 14n;

const SEGMENTS = 254; // a request's data buffers at most
const SECTORS_AT_ONCE = 1 << 22;
const DISCARD_ALIGN = 8; // sectors: a block of 4 KiB
const HEADER = 16;
const ID_SIZE = 20;
const BATCH = 512 << 10;

export class Block extends Device {
  // disk is what holds the blocks (disk.js), and index the disk's place
  // among the guest's. failed is told of what a disk could not do.
  constructor(disk, index, failed = () => {}) {
    // struct virtio_blk_config.
    const config = new Uint8Array(60);
    const d = new DataView(config.buffer);
    d.setBigUint64(0, BigInt(disk.size / 512), true);
    d.setUint32(12, SEGMENTS, true);
    // One range a request, of any length, in whole blocks.
    d.setUint32(36, SECTORS_AT_ONCE, true);
    d.setUint32(40, 1, true);
    d.setUint32(44, DISCARD_ALIGN, true);
    d.setUint32(48, SECTORS_AT_ONCE, true);
    d.setUint32(52, 1, true);
    config[56] = 1; // zeros may be written by freeing the range
    super(2, {
      features: F_SEG_MAX | (disk.readOnly ? F_READ_ONLY : F_FLUSH | F_DISCARD | F_WRITE_ZEROES),
      config, queues: [128],
    });
    Object.assign(this, { disk, name: `roomette-${index}`, failed });
  }
  kick() {
    const q = this.queues[0];
    let served = false, chain;
    while (q && (chain = q.pop())) {
      q.push(chain.head, this.serve(chain));
      served = true;
    }
    if (served && !q.quiet()) this.interrupt();
  }
  // serve does what a chain asks, and says how much of it the device
  // wrote: a read's data, and the status.
  serve(chain) {
    const ins = chain.in;
    if (!ins.length || size(chain.out) < HEADER) return 0; // not a request
    // The header, which the driver gives a buffer of its own, and the
    // data that follows it.
    let out = chain.out, header = out[0];
    if (header.length === HEADER) out = out.slice(1);
    else {
      header = new Uint8Array(HEADER);
      let at = 0;
      out = out.flatMap((b) => {
        const take = Math.min(HEADER - at, b.length);
        header.set(b.subarray(0, take), at);
        at += take;
        return take < b.length ? [b.subarray(take)] : [];
      });
    }
    // The status is the last byte that the driver gave the device.
    const last = ins[ins.length - 1];
    const status = last.subarray(last.length - 1);
    const into = ins.slice(0, -1);
    if (last.length > 1) into.push(last.subarray(0, last.length - 1));
    const d = new DataView(header.buffer, header.byteOffset, HEADER);
    const op = d.getUint32(0, true);
    let written = 0;
    try {
      written = this.request(op, Number(d.getBigUint64(8, true)), out, into);
      status[0] = OK;
    } catch (err) {
      status[0] = err === UNSUPPORTED ? UNSUPPORTED : IO_ERROR;
      if (typeof err !== "number") this.failed(err);
    }
    return written + 1;
  }
  // request serves one request and returns how much it read into the
  // driver's buffers; it throws how the request failed.
  request(op, sector, out, into) {
    const disk = this.disk, sectors = disk.size / 512;
    const within = (first, count) => {
      if (first > sectors || count > sectors - first) throw IO_ERROR;
    };
    const writable = () => {
      if (disk.readOnly) throw IO_ERROR;
    };
    switch (op) {
      case IN:
      case OUT: {
        const bufs = op === IN ? into : out, length = size(bufs);
        if (op === OUT) writable();
        if (length % 512) throw IO_ERROR;
        within(sector, length / 512);
        this.transfer(op, bufs, sector * 512, length);
        return op === IN ? length : 0;
      }
      case FLUSH:
        if (!disk.readOnly) disk.flush();
        return 0;
      case GET_ID: {
        const id = new Uint8Array(ID_SIZE);
        new TextEncoder().encodeInto(this.name, id);
        let at = 0;
        for (const b of into) {
          b.set(id.subarray(at, at + b.length));
          at += Math.min(b.length, ID_SIZE - at);
        }
        return at;
      }
      case DISCARD:
      case WRITE_ZEROES: {
        // One range: its first sector, how many, and whether zeros may be
        // written by freeing them.
        writable();
        if (size(out) !== 16) throw IO_ERROR;
        const range = new Uint8Array(16);
        let at = 0;
        for (const b of out) range.set(b, (at += b.length) - b.length);
        const r = new DataView(range.buffer);
        const first = Number(r.getBigUint64(0, true)), count = r.getUint32(8, true);
        within(first, count);
        if (op === DISCARD) disk.discard(first * 512, count * 512);
        else disk.zero(first * 512, count * 512);
        return 0;
      }
    }
    throw UNSUPPORTED;
  }

  // A request is contiguous on disk even when its pages in the guest
  // are scattered. Keep a single view where possible. Otherwise batch
  // the file calls through one buffer, reused across synchronous kicks.
  transfer(op, bufs, at, length) {
    if (!length) return;
    const disk = this.disk, first = bufs[0];
    let end = first.byteOffset;
    for (const b of bufs) {
      if (b.buffer !== first.buffer || b.byteOffset !== end) break;
      end += b.length;
    }
    if (end - first.byteOffset === length) {
      const view = bufs.length === 1 ? first : new Uint8Array(first.buffer, first.byteOffset, length);
      if (op === IN) disk.read(view, at);
      else disk.write(view, at);
      return;
    }
    // An in-memory disk already copies straight between the two arrays.
    if (disk.data) {
      for (const b of bufs) {
        if (op === IN) disk.read(b, at);
        else disk.write(b, at);
        at += b.length;
      }
      return;
    }
    const scratch = this.scratch ??= new Uint8Array(BATCH);
    let i = 0, offset = 0;
    while (length) {
      const batch = scratch.subarray(0, Math.min(length, BATCH));
      if (op === IN) disk.read(batch, at);
      for (let pos = 0; pos < batch.length;) {
        const b = bufs[i], n = Math.min(batch.length - pos, b.length - offset);
        if (op === IN) b.set(batch.subarray(pos, pos + n), offset);
        else batch.set(b.subarray(offset, offset + n), pos);
        pos += n;
        offset += n;
        if (offset === b.length) {
          i++;
          offset = 0;
        }
      }
      if (op === OUT) disk.write(batch, at);
      at += batch.length;
      length -= batch.length;
    }
  }
}
