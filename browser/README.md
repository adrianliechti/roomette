# Roomette in a web page

An SDK that boots Linux in a page of the browser: the kernel in a worker, on the browser's own WebAssembly engine, with the guest's ARM64 and x86-64 code translated to WebAssembly where it is hot.

```js
import { boot } from "./roomette/roomette.js";

const vm = await boot({ disks: [{ opfs: "data", format: "data" }] });
vm.addEventListener("output", (e) => terminal.write(e.data)); // Uint8Array
terminal.onData((text) => vm.write(text));
terminal.onResize(({ cols, rows }) => vm.resize(cols, rows));
```

That is the base shell on the console, with a disk at `/data` that is there again when the page is. [examples/browser](../examples/browser) is a page made of this, with a plain terminal.

It needs Chrome or Edge: the kernel switches its tasks with JSPI (`WebAssembly.Suspending`). Disks in the browser's private file system and the service worker need a secure context, which `https:` and `localhost` are.

## The files

A page imports `roomette.js`, which finds the rest beside itself:

| File | What it is |
| --- | --- |
| `roomette.js`, `roomette.d.ts` | What the page imports, and its types. |
| `worker.js`, `host/` | The host, a module worker: the kernel's imports, the guest's devices and the glue to the guest CPU. |
| `sw.js` | A service worker that serves the guest's TCP ports as addresses of the page's origin. |
| `roomette.wasm` | The kernel: Roomette's 32-bit bundle (`roomette.Bundle32`), with its initramfs. |
| `cpu.wasm` | The guest CPU: [`./cpu`](cpu), the interpreters and the translators to WebAssembly, compiled for `js/wasm`. |
| `wasm_exec.js` | Go's loader for `cpu.wasm`, from the Go that compiled it. |

The last three are built, not written. `go run ./examples/browser -dist DIR` writes the example's page to `DIR` and all of the above to `DIR/roomette`, for any server of static files. A Go program gets the same from `browser.Assets()`, which compiles the guest CPU with the Go command.

Compile the guest CPU with Go 1.28 or later where you can: its interpreters run faster than with 1.27, and it is smaller. Leave `GOWASM=stackswitch` unset: browsers have WebAssembly's stack switching only behind a flag, and V8 does not suspend a task of the kernel (JSPI) once such code ran on its stack, so the guest stops while it boots.

## A guest

`boot(options)` resolves with a `Machine` once the kernel runs, and rejects if the guest cannot start. Every option has a default.

| Option | Purpose |
| --- | --- |
| `memory` | The guest's memory in MiB, from 64 to 3968: 256 if not given. The tab takes about twice as much, because the guest CPU keeps a copy for its interpreters. |
| `disks` | Up to 29 disks. The worker opens them concurrently and assigns names in the order given, from `/dev/vda` through `/dev/vdz` and then `/dev/vdaa` through `/dev/vdac`. See [Disks](#disks). |
| `files` | Files for the kernel's initramfs, by their paths, each executable; a name that ends in a slash is a directory. One named `init` is the guest's first program in place of the kernel's own, as with the Go host's `Config.InitFiles`. |
| `archives` | Archives (cpio, newc) for the initramfs, after the kernel's own. |
| `cmdline`, `append` | The kernel's command line, in place of the kernel's own, and more after it. |
| `columns`, `rows` | The console's window: 80 by 24 if not given. |
| `kernel`, `cpu`, `loader`, `worker` | Where the files above are, if not beside `roomette.js`. The kernel and the guest CPU may be addresses, bytes, a `Response` or a `WebAssembly.Module`. |
| `jit` | `false` for the interpreters alone. |

A `Machine` has:

| Member | Purpose |
| --- | --- |
| `write(data)` | Types text or bytes at the console. |
| `resize(columns, rows)` | Gives the console's window another size; the guest's programs are told (`SIGWINCH`). |
| `"output"` event | What the console printed, a `Uint8Array` in `event.data`. Output from before the first listener is kept for it, so a page that awaits `boot` and then listens sees the kernel's messages. |
| `ports`, `"ports"` event | The TCP ports that the guest's programs listen on. |
| `connect(port)` | A stream to a TCP port of the guest: `{ readable, writable, close }`. |
| `listen(port, accept)` | Takes the streams that the guest's programs open to a port of the page. |
| `serve()` | The guest's TCP ports as addresses of the page's origin. See [Ports](#ports). |
| `disks`, `usage()` | The guest's disks, and what each takes of the browser's storage now. |
| `exited`, `"exit"` event | The guest's exit code: 0 when it powers off, 1 when it halts, 2 when it restarts, 253 when its kernel panics. `exited` resolves with `null` if the guest was terminated or stopped by an error, which the `"error"` event has. |
| `terminate()` | Ends the guest where it is, as a machine whose power goes. Its disks keep what it had them flush, and are free for another guest once this resolves. |

A page may run several guests, each in a worker of its own.

## Disks

| Disk | What the guest has |
| --- | --- |
| `{ opfs: "name" }` | A disk in the origin's private file system (OPFS), which lasts. With `format: "data"` a new one is the kernel's data disk: ext4 with the label `kwdata`, which the kernel's `/init` mounts at `/data` and grows to the disk's `size`, 4 GiB if not given. Without a format a new one is `size` bytes of zeros. `readOnly: true` keeps the guest from writing. |
| `{ blob }` | An image in a `Blob`, such as a `File` that the user chose, read-only. The worker reads the parts that the guest asks for. |
| `{ url }` | An image at an address, fetched when the guest starts, read-only. |
| `{ data }` | An image in memory. What the guest writes to it is gone with the guest. |

```js
const vm = await boot({
  disks: [
    { opfs: "data", format: "data", size: 16 * 2 ** 30 },
    { blob: input.files[0] },
  ],
});
```

**A disk in OPFS takes the space of what is on it, not of its size.** A browser has no sparse files to offer: it counts a file's whole length against the origin's quota, and a private window refuses a file of a few GiB outright. So the disk's file holds the blocks of 4 KiB that the guest wrote, wherever on the disk they are, and tables that say where each is ([host/disk.js](host/disk.js)). A data disk of 4 GiB with nothing on it is a file of about 2 MiB. What the guest discards is used for its next writes, and once more than 1 MiB and an eighth of the file are free, the file's last blocks move into the free ones and the file is that much shorter: the kernel's `/init` mounts the data disk with `discard`, so the file gives back what a deleted file took.

The guest's flush, such as `fsync` or ext4's commit each second, is where the tables reach the file. A page that is closed or a browser that crashes while the guest runs leaves the disk as the guest last flushed it, plus the writes to blocks that were there before: what a drive with a write cache keeps when its power fails, and what a journal is for. A flush also has the browser write the file to the drive; `sync: false` leaves that out, for a disk whose flushes then cost nothing but which a power failure of the computer may damage.

One guest may have a disk at a time: `boot` rejects for a disk that another page or guest has open, with the disk's index in the error's `disk`.

`disks` is what the origin has:

```js
import { disks } from "./roomette/roomette.js";

await disks.list();                 // [{ name: "data", stored: 2355200 }]
await disks.import("root", file);   // store an image as a disk
await disks.remove("data");
await disks.persist();              // ask the browser to keep the storage when space is short
await disks.estimate();             // { usage, quota }
```

A browser may clear an origin's storage when the computer runs out of space, unless `persist()` was granted. An image that `import` stored is a disk as it is, `{ opfs: "root" }`: the guest writes to it in place, and it stays as large as the image is.

**A distribution** boots as on the Go host: the kernel's `/init` looks for a disk whose ext4 or erofs volume is labelled `kwroot`, lays an overlay over it whose changes live on the data disk, and starts its init. Without one it starts the base shell. The image must be one that the kernel reads as it is; an image that the Go host keeps compressed ([`zdisk`](../zdisk)) is not decompressed here.

## Ports

`connect(port)` is a stream to a TCP port of the guest's `127.0.0.1`, with no network in between: the guest's virtio-vsock device carries it to `kwbox loopback` in the guest, which the Go host's shared localhost uses too.

```js
const { readable, writable } = vm.connect(8080);
const writer = writable.getWriter();
await writer.write("GET / HTTP/1.0\r\n\r\n");
await writer.close(); // the guest's server reads the end, and still answers
console.log(await new Response(readable).text());
```

`connect(port, { vsock: true })` is a stream to a program of the guest that listens on an `AF_VSOCK` socket, which is how a page runs a program in the guest and has its input and output:

```sh
kwbox vsock listen -d 7000 -- /bin/sh -c 'read -r name; echo "hello $name"'
```

`listen(port, accept)` is the other way round: a port of the page's that the guest's programs open streams to, as an `AF_VSOCK` stream to that port of the host (CID 2). It is how a guest without a network reaches something outside itself, through whatever the page relays its streams to:

```js
vm.listen(5000, async ({ readable, writable }) => {
  await readable.pipeTo(somewhere.writable);   // what the guest's program sends
});
```

```sh
kwbox vsock open 0,1=5000 -- /bin/sh -c 'echo "hello from the guest"'
```

Each side of a stream waits for the other: the guest's program sends on as `readable` is read, and a write to `writable` takes as long as the guest needs to have room for it, so a stream that is piped keeps no more in the page than a buffer's worth. A stream is over once either side closed it: `close()` ends both directions, and after the guest's program closed its end, `readable` ends and a write fails.

`serve()` makes the guest's ports addresses that a frame, a window or `fetch` can open: `port/8080/` of the service worker's scope is port 8080 of the guest.

```js
const served = await vm.serve();          // registers sw.js beside the page
frame.src = served.url(8080);             // …/port/8080/
```

A service worker controls the addresses below its own, so the page has a script beside itself that imports the SDK's:

```js
// sw.js
importScripts("roomette/sw.js");
```

The service worker sends each request as HTTP/1.1 over a stream of `connect`, one for each request, to the page that serves a guest. A page of the guest's that asks for root-relative addresses (`/app.js`) gets them from its port too, and a redirect to another port of the guest's `localhost` goes to that port's address.

A service worker does not see WebSockets, so a page of the guest's has them another way: the service worker puts a script first into each HTML page that it serves for a window or a frame (`port/ws.js` of its scope), whose `WebSocket` opens an address of the guest's (the page's own host, or a port of `localhost`) as a stream to that port and speaks the protocol over it itself. The guest's server sees a client of its own `localhost`, as for the requests. A `WebSocket` to any other address is the browser's own.

What does not go: cookies, which a service worker can neither read nor set, the WebSockets of a page's workers, and a page whose content security policy admits no script of its origin (one with a nonce is given the nonce).

A server that expects to be at the root of its origin, as most web applications do, can be the origin's. The page's own script says so before it imports the SDK's:

```js
// sw.js
self.roomette = { root: 8080, own: ["vm/"], home: "vm/", ports: false };
importScripts("roomette/sw.js");
```

| | |
| --- | --- |
| `root` | A port of the guest that answers for the scope itself: every address of the scope that is not `port/N/…` is that port's, at the same path. |
| `own` | What stays the page's: the beginnings, within the scope, of the addresses of the page that runs the guest and of its files, which the guest's server must not hide. |
| `home` | Where a window goes that asks for the guest while no page serves one: the page that runs it. |
| `ports` | `false` leaves `root` as the guest's only port here: `port/N/…` is a path of it like any other, and an address of the guest's `localhost` leads nowhere. For a guest whose `root` is a gate that the rest is to be reached through. |

The page that runs the guest is then one of `own`, and registers the service worker for the scope above itself, which the server has to allow with the response header `Service-Worker-Allowed`:

```js
await vm.serve({ serviceWorker: "/vm/sw.js", scope: "/" });
```

Another site can send a window to an address of the guest's, and a form with it. The service worker sends a form on only for a page of its own origin: the guest's server sees its own origin on every request, and would take the other site's form for one of its own pages'.

## What a guest in a page does not have

- A network: there is no `eth0`. The guest reaches nothing outside itself but what the page relays for it (`listen`), and the page reaches the guest's ports as above.
- More than one CPU, shared directories, and the balloon that gives memory back to the host.
- A terminal: the SDK gives the console's bytes and takes what is typed. A page shows them with a terminal emulator such as xterm.js; the example's draws plain text only.

## Tests

```sh
cd browser && node --test                       # the disks' store against a file in memory, and the service worker against a guest of the test's
go run ./examples/browser &
node examples/browser/e2e.cjs                   # the example and the SDK in headless Chromium (Playwright)
```

The WebSockets of a guest's pages are checked with a server of the guest's, which the example puts into its initramfs:

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o /tmp/guest/wsecho ./examples/browser/wsecho
go run ./examples/browser -files /tmp/guest &
node examples/browser/e2e.cjs
```
