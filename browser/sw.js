// Roomette's service worker: it serves port/N/... of its scope from TCP
// port N of a guest that a page of the origin runs (Machine.serve of
// roomette.js), so that a frame or a window of the browser shows what a
// program of the guest serves, such as a web server that its shell started.
//
// A page registers this file where its scope covers the page, or a script
// of its own there that imports it:
//
//	importScripts("roomette/sw.js");
//
// The browser opens no TCP connections for a page, so a request goes as a
// stream to the page that runs the guest: the service worker asks the
// pages of its origin for one, the page that serves a guest answers with a
// MessagePort, and that page's worker (worker.js) connects it to the port
// of the guest's loopback through its virtio-vsock device and kwbox
// loopback in the guest. Over the stream goes HTTP/1.1, one request for
// each connection: the guest's server sees a client on its own 127.0.0.1
// that asks for host localhost:N.
//
// A page of the guest asks for root-relative addresses too (/app.js,
// /api): those go to its port as well, by the address of the page that
// asks (its referrer, or the client that it is), as far as they are within
// the service worker's scope.
//
// A service worker does not see WebSockets, so a page of the guest's opens
// its own another way: its HTML gets a script first (port/ws.js of the
// scope, which is shim below) whose WebSocket, for an address of the
// guest's, asks the service worker for a stream to the port ({type:
// "roomette:dial", id, port}, answered with {type: "roomette:dialed", id}
// and a MessagePort) and speaks the protocol over it itself. A WebSocket
// to anywhere else is the browser's own.
//
// What does not go: cookies, which a service worker can neither read nor
// set, and the WebSockets of a page's workers. A response's body is the
// guest's as it sent it, so the request asks for no content encoding.
//
// A script that imports this one may say more first, as self.roomette:
//
//	self.roomette = { root: 8080, own: ["vm/"], home: "vm/" };
//	importScripts("roomette/sw.js");
//
// root is a port of the guest that answers for the scope itself: every
// address of the scope that is not port/N/... is that port's, at the same
// path, so that the guest's server is the origin's as it would be on a host
// of its own. own is what stays the page's then, by the beginnings of the
// addresses within the scope: the page that runs the guest and its files,
// which root must not hide. home is where a window goes that asks for the
// guest while no page serves one: the page that runs it. ports: false
// leaves root as the guest's only port here: port/N/... is a path of it
// like any other, and an address of the guest's localhost is not led
// anywhere, so that nothing of the guest is reached past the server that
// root is, which may be its gate.
//
// Another site's page can send a window here, and a form with it. A form
// is sent on only for a page of this origin, by its referrer: the guest's
// server sees its own origin on what this sends, and would take the other
// site's form for its own page's.

// The directory that the scope is, and an address of the guest's in it:
// port/8080/index.html is /index.html of port 8080.
const BASE = new URL(self.registration.scope).pathname.replace(/[^/]*$/, "");
const GUEST = new RegExp("^" + BASE.replace(/[.*+?^${}()|[\]\\]/g, "\\$&") + "port/(\\d{1,5})(/.*)?$");

// The script that a page of the guest's has its WebSockets from.
const SHIM = BASE + "port/ws.js";

// What the importing script said (self.roomette).
const CONFIG = self.roomette || {};
const ROOT = Number.isInteger(CONFIG.root) && CONFIG.root > 0 && CONFIG.root < 65536 ? CONFIG.root : null;
const within = (path) => BASE + String(path).replace(/^\/+/, "");
const OWN = ROOT === null ? [] : (Array.isArray(CONFIG.own) ? CONFIG.own : []).map(within);
const HOME = typeof CONFIG.home === "string" ? within(CONFIG.home) : null;
// Whether the guest's other ports have addresses here.
const PORTS = ROOT === null || CONFIG.ports !== false;

// The address of a path of a port of the guest's: port/N/..., or for the
// root's port the path itself.
const address = (port, path) => (port === ROOT ? BASE.slice(0, -1) : `${BASE}port/${port}`) + path;

// How long a page has to answer for its guest.
const ANSWER_MS = 3000;

// The request's headers that are the connection's, not the request's, or
// that this sets itself.
const HOP = new Set(["host", "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade", "te", "trailer",
  "content-length", "accept-encoding", "origin", "referer"]);
// And the response's.
const HOP_RESPONSE = new Set(["connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade", "trailer"]);

const encoder = new TextEncoder();
const decoder = new TextDecoder();

self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (event) => event.waitUntil(self.clients.claim()));

// Where an address of this origin is in the guest: {port, path}, or null
// for one that is none of the guest's.
function inGuest(address) {
  try {
    const url = new URL(address);
    if (url.origin !== location.origin) return null;
    const m = PORTS && url.pathname.match(GUEST);
    if (m) {
      const port = Number(m[1]);
      return port > 0 && port < 65536 ? { port, path: m[2] || "" } : null;
    }
    if (ROOT === null || !url.pathname.startsWith(BASE) || OWN.some((own) => url.pathname.startsWith(own))) return null;
    return { port: ROOT, path: url.pathname.slice(BASE.length - 1) };
  } catch {
    return null;
  }
}

// The guest's port that an address of this origin names, or null.
const portOf = (address) => inGuest(address)?.port ?? null;

// Whether an address is a page's of this origin.
function here(address) {
  try {
    return new URL(address).origin === location.origin;
  } catch {
    return false;
  }
}

self.addEventListener("fetch", (event) => {
  const req = event.request;
  const url = new URL(req.url);
  if (url.origin !== location.origin) return;
  if (url.pathname === SHIM) {
    event.respondWith(new Response(`(${shim})(${JSON.stringify(BASE)}, ${ROOT}, ${JSON.stringify(OWN)}, ${PORTS});\n`, {
      headers: { "Content-Type": "text/javascript; charset=utf-8", "Cache-Control": "no-cache" },
    }));
    return;
  }
  const m = PORTS ? url.pathname.match(GUEST) : null;
  if (m) {
    const port = Number(m[1]);
    if (!(port > 0 && port < 65536)) return;
    // port/8080 is the directory, where relative addresses resolve.
    if (!m[2]) event.respondWith(Response.redirect(`${BASE}port/${port}/${url.search}`, 302));
    else event.respondWith(guest(port, m[2] + url.search, req));
    return;
  }
  // The page's own, which the root's port does not answer for.
  if (OWN.some((own) => url.pathname.startsWith(own))) return;
  // An address that names no port is the guest's for a page of one of its
  // ports, whose root-relative address it is, and else where the root's
  // port answers for the scope. answer is the guest's response for a page
  // of port from (null for a page that is none of the guest's), or null
  // for a request that is the browser's own.
  const answer = (from) => {
    if (from !== null && from !== ROOT) {
      // A page goes where its relative addresses resolve as the guest's.
      return req.mode === "navigate" ? Response.redirect(`${BASE}port/${from}${url.pathname}${url.search}`, 302)
        : guest(from, url.pathname + url.search, req);
    }
    if (ROOT === null || !url.pathname.startsWith(BASE)) return null;
    return guest(ROOT, url.pathname.slice(BASE.length - 1) + url.search, req);
  };
  // Whose page asks, the referrer says, or else the client: a stylesheet's
  // images, or a page without referrers. Which pages are the guest's is
  // remembered, so that the others' requests are the browser's own again
  // after their first.
  const known = portOf(req.referrer) ?? (event.clientId ? asked.get(event.clientId) : null);
  if (known !== undefined) {
    const response = answer(known);
    if (response) event.respondWith(response);
    return;
  }
  event.respondWith((async () => {
    const client = await self.clients.get(event.clientId);
    const port = client ? portOf(client.url) : null;
    if (asked.size >= 1000) asked.clear();
    asked.set(event.clientId, port);
    return answer(port) ?? fetch(req);
  })());
});

// The guest's port that each client's page is of, or null, by the
// client's ID, for as long as the service worker runs.
const asked = new Map();

// guest answers a request with what port of the guest answers for path.
async function guest(port, path, req) {
  // A form that a page of another site sends a window here with.
  if (req.mode === "navigate" && req.method !== "GET" && req.method !== "HEAD" && !here(req.referrer)) {
    return failure(403, "A form is sent to the guest only for a page of this address.");
  }
  const stream = await dial(port);
  if (!stream) {
    // A window goes to the page that runs the guest; a frame or a script
    // of a page is told.
    if (HOME !== null && req.mode === "navigate" && req.destination === "document") return Response.redirect(HOME, 302);
    return failure(503, `No page serves a guest here: open the <a href="${HOME ?? BASE}">page that runs it</a>, and then this again.`);
  }
  const body = req.method === "GET" || req.method === "HEAD" ? null : new Uint8Array(await req.arrayBuffer());
  const host = `localhost:${port}`;
  let head = `${req.method} ${path} HTTP/1.1\r\nHost: ${host}\r\nConnection: close\r\nAccept-Encoding: identity\r\n`;
  for (const [name, value] of req.headers) if (!HOP.has(name)) head += `${name}: ${value}\r\n`;
  // The guest's server sees its own origin, as for a browser on its host.
  const from = inGuest(req.referrer);
  if (from && from.port === port) head += `Referer: http://${host}${from.path || "/"}\r\n`;
  if (body) head += `Origin: http://${host}\r\nContent-Length: ${body.length}\r\n`;
  head += "\r\n";

  stream.write(encoder.encode(head));
  if (body && body.length) stream.write(body);
  try {
    return await response(stream, port, req.method, req.mode === "navigate");
  } catch (err) {
    stream.close();
    return failure(502, `Port ${port} of the guest: ${escapeHTML(err.message)}`);
  }
}

// dial is a stream to a port of the guest, or null if no page has one.
// The pages of the origin that are none of the guest's are asked: a page
// that serves a guest answers with a MessagePort, one that has the SDK but
// no guest says so, and any other page says nothing (roomette.js). The
// page that answered before and that the user had in front last is asked
// first, alone, so that with several guests a port is of the same guest
// each time; else everyone is asked and the first answer is taken.
const hosts = new Set(); // the clients that answered with a stream
const waiting = new Map();
let dials = 0;
async function dial(port) {
  const channel = await channelTo(port);
  return channel && reader(channel);
}

// channelTo is the MessagePort of a stream to a port of the guest, whose
// other end is the worker of the page that runs it (relay of worker.js).
async function channelTo(port) {
  // The clients come in the order that they last had the focus in.
  const all = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
  const pages = all.filter((c) => portOf(c.url) === null);
  const last = pages.find((c) => hosts.has(c.id));
  let channel = last ? await ask([last], port, 1000) : null;
  if (!channel) channel = await ask(pages.filter((c) => c !== last), port, ANSWER_MS);
  return channel;
}

// ask asks pages for a stream to a port, and gives the first that comes,
// or null once all of them said that they have none or the time is over.
function ask(pages, port, ms) {
  if (!pages.length) return null;
  const id = `${Date.now()}-${++dials}`;
  return new Promise((resolve) => {
    let left = pages.length;
    const done = (channel) => {
      clearTimeout(timer);
      waiting.delete(id);
      resolve(channel);
    };
    const timer = setTimeout(done, ms, null);
    waiting.set(id, (channel) => {
      if (channel || --left === 0) done(channel);
    });
    // flow: this end says what it took of the stream (reader, and shim).
    for (const page of pages) page.postMessage({ type: "roomette:connect", id, port, flow: true });
  });
}

self.addEventListener("message", (event) => {
  const m = event.data;
  if (m && m.type === "roomette:dial") {
    // A page of the guest's wants a stream of its own, for a WebSocket.
    const page = event.source;
    const answer = async () => {
      const channel = Number.isInteger(m.port) && m.port > 0 && m.port < 65536 && (PORTS || m.port === ROOT) ? await channelTo(m.port) : null;
      if (channel) page.postMessage({ type: "roomette:dialed", id: m.id }, [channel]);
      else page.postMessage({ type: "roomette:dialed", id: m.id, error: "no page serves a guest here" });
    };
    event.waitUntil(answer());
    return;
  }
  if (!m || (m.type !== "roomette:stream" && m.type !== "roomette:none")) return;
  const channel = m.type === "roomette:stream" ? event.ports[0] : null;
  if (channel) hosts.add(event.source.id);
  else hosts.delete(event.source.id);
  const take = waiting.get(m.id);
  if (take) take(channel);
  else if (channel) {
    // Another page answered first.
    channel.postMessage({ type: "close" });
    channel.close();
  }
});

// reader is the service worker's end of a stream to the guest: next()
// gives what the guest sent, a chunk at a time, and null at its end. The
// guest sends on as its chunks are taken.
function reader(port) {
  const chunks = [];
  let done = false, error = null, wake = null, took = 0;
  port.onmessage = (e) => {
    const m = e.data;
    if (m.type === "data") chunks.push(new Uint8Array(m.data));
    else if (m.type === "end") done = true;
    else if (m.type === "error") [done, error] = [true, m.message];
    const w = wake;
    wake = null;
    if (w) w();
  };
  let closed = false;
  return {
    write(data) {
      port.postMessage({ type: "data", data }, [data.buffer]);
    },
    async next() {
      while (!chunks.length && !done) await new Promise((resolve) => (wake = resolve));
      if (chunks.length) {
        const chunk = chunks.shift();
        took += chunk.length;
        if (!closed && (took >= 65536 || !chunks.length)) {
          port.postMessage({ type: "took", n: took });
          took = 0;
        }
        return chunk;
      }
      if (error) throw new Error(error);
      return null;
    },
    close() {
      if (closed) return;
      closed = true;
      port.postMessage({ type: "close" });
      port.close();
    },
  };
}

const concat = (a, b) => {
  if (!a.length) return b;
  const c = new Uint8Array(a.length + b.length);
  c.set(a);
  c.set(b, a.length);
  return c;
};

// find is where the bytes of what are in b, or -1.
function find(b, what) {
  outer: for (let i = 0; i + what.length <= b.length; i++) {
    for (let k = 0; k < what.length; k++) if (b[i + k] !== what[k]) continue outer;
    return i;
  }
  return -1;
}
const CRLF = [13, 10];
const CRLFCRLF = [13, 10, 13, 10];

// response reads the guest's response: its head here, its body as the
// Response's stream reads it. page says that it is for a window or a
// frame to show, and not for a script of a page's.
async function response(stream, port, method, page) {
  let buf = new Uint8Array(0);
  for (;;) {
    let end;
    while ((end = find(buf, CRLFCRLF)) < 0) {
      if (buf.length > 1 << 20) throw new Error("a response's head of over 1 MiB");
      const chunk = await stream.next();
      if (!chunk) {
        throw new Error(buf.length ? "the response ended within its head"
          : "nothing answered. Is a program of the guest listening on it, at 127.0.0.1 or at all addresses?");
      }
      buf = concat(buf, chunk);
    }
    const lines = decoder.decode(buf.subarray(0, end)).split("\r\n");
    buf = buf.subarray(end + 4);
    const status = lines[0].match(/^HTTP\/\d(?:\.\d)? (\d{3})(?: (.*))?$/);
    if (!status) throw new Error(`not an HTTP response: ${lines[0].slice(0, 80)}`);
    const code = Number(status[1]);
    // An interim response, such as 100 Continue: the final one follows.
    if (code >= 100 && code < 200) continue;
    const headers = new Headers();
    let chunked = false, length = -1;
    for (const line of lines.slice(1)) {
      const colon = line.indexOf(":");
      if (colon <= 0) continue;
      const name = line.slice(0, colon).trim().toLowerCase();
      let value = line.slice(colon + 1).trim();
      if (name === "transfer-encoding") chunked = /chunked/i.test(value);
      if (name === "content-length") length = Number(value);
      if (HOP_RESPONSE.has(name)) continue;
      if (name === "location") value = relocate(value, port);
      try {
        headers.append(name, value);
      } catch {
        // A header that a service worker may not set, such as Set-Cookie.
      }
    }
    if (chunked) headers.delete("content-length");
    if (code < 200 || code > 599) throw new Error(`status ${code}`);
    const empty = method === "HEAD" || code === 204 || code === 205 || code === 304;
    let parts = chunks(buf, stream, empty ? "none" : chunked ? "chunked" : length >= 0 ? "length" : "eof", length);
    // A page of the guest's has its WebSockets from the script that goes
    // first in it.
    if (page && !empty && /^text\/html\b/i.test(headers.get("content-type") || "")) {
      const nonce = (headers.get("content-security-policy") || "").match(/'nonce-([A-Za-z0-9+/_=-]+)'/);
      parts = inject(parts, `<script src="${SHIM}"${nonce ? ` nonce="${nonce[1]}"` : ""}></script>`);
      headers.delete("content-length");
    }
    let body = null;
    if (empty) stream.close();
    else {
      body = new ReadableStream({
        async pull(controller) {
          try {
            for (;;) {
              const { value, done } = await parts.next();
              if (done) {
                controller.close();
                stream.close();
                return;
              }
              if (value.length) return controller.enqueue(value);
            }
          } catch (err) {
            controller.error(err);
            stream.close();
          }
        },
        cancel() {
          stream.close();
        },
      });
    }
    const init = { status: code, headers };
    // A reason phrase that a Response takes.
    if (/^[\t\x20-\x7e]*$/.test(status[2] || "")) init.statusText = status[2] || "";
    return new Response(body, init);
  }
}

// chunks gives the chunks of a response's body: those of its chunked
// encoding, as many bytes as its length, or what comes until the stream's
// end. first is what came with the head.
async function* chunks(first, stream, kind, length) {
  if (kind === "none") return;
  if (kind === "eof") {
    yield first;
    for (let c; (c = await stream.next());) yield c;
    return;
  }
  if (kind === "length") {
    let left = length;
    for (let c = first; left > 0; c = await stream.next()) {
      if (!c) throw new Error(`the body ended ${left} bytes short`);
      const take = c.subarray(0, left);
      left -= take.length;
      yield take;
    }
    return;
  }
  let buf = first;
  const more = async () => {
    const c = await stream.next();
    if (!c) throw new Error("the body ended within a chunk");
    buf = concat(buf, c);
  };
  for (;;) {
    let i;
    while ((i = find(buf, CRLF)) < 0) await more();
    const size = parseInt(decoder.decode(buf.subarray(0, i)).split(";")[0].trim(), 16);
    buf = buf.subarray(i + 2);
    if (!(size >= 0)) throw new Error("a chunk without a size");
    if (size === 0) return; // trailers, if any, are left
    for (let left = size; left > 0;) {
      if (!buf.length) await more();
      const take = buf.subarray(0, left);
      left -= take.length;
      buf = buf.subarray(take.length);
      yield take;
    }
    while (buf.length < 2) await more();
    buf = buf.subarray(2);
  }
}

// inject gives the parts of an HTML document with a tag in it, where a
// script runs before the document's own: after the tag that opens its
// head, or else after the one that opens the document, or its doctype.
async function* inject(parts, tag) {
  const latin = new TextDecoder("latin1"); // a character for each byte
  let buf = new Uint8Array(0);
  let placed = false;
  const place = (last) => {
    // Not UTF-16, where the tag would not be one.
    if (buf.length >= 2 && ((buf[0] === 0xfe && buf[1] === 0xff) || (buf[0] === 0xff && buf[1] === 0xfe))) return [buf];
    const text = latin.decode(buf);
    const head = text.match(/<head(?:\s[^>]*)?>/i);
    if (!head && !last && buf.length < 65536 && !/<body[\s>]/i.test(text)) return null;
    const after = head || text.match(/<html(?:\s[^>]*)?>/i) || text.match(/<!doctype[^>]*>/i);
    const at = after ? after.index + after[0].length : 0;
    return [buf.subarray(0, at), encoder.encode(tag), buf.subarray(at)];
  };
  for await (const part of parts) {
    if (placed) {
      yield part;
      continue;
    }
    buf = concat(buf, part);
    const out = place(false);
    if (!out) continue;
    placed = true;
    for (const b of out) if (b.length) yield b;
  }
  if (!placed && buf.length) for (const b of place(true)) if (b.length) yield b;
}

// relocate has a redirect of the guest's go to its port here: a
// root-relative address, or one of the guest's own localhost, whose other
// ports are here too.
function relocate(location, port) {
  if (location.startsWith("/") && !location.startsWith("//")) return address(port, location);
  try {
    const url = new URL(location);
    if (url.protocol === "http:" && ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname)) {
      const to = Number(url.port || 80);
      if (PORTS || to === ROOT) return address(to, `${url.pathname}${url.search}${url.hash}`);
    }
  } catch {
    // Relative to the request's address, which is here as in the guest.
  }
  return location;
}

const escapeHTML = (s) => s.replace(/[&<>"]/g, (c) => `&#${c.charCodeAt(0)};`);

function failure(status, html) {
  return new Response(`<!doctype html><meta charset="utf-8"><title>Roomette</title><p style="font:14px ui-monospace,monospace">${html}`,
    { status, headers: { "Content-Type": "text/html; charset=utf-8" } });
}

// shim is the script that a page of the guest's runs before its own
// (port/ws.js): it stands for the page's WebSocket. An address of the
// guest's (the page's own host, whose paths are the guest's as the page's
// are, or a port of localhost) is a stream to that port of the guest,
// which the service worker gets for the page, and over which this speaks
// the protocol (RFC 6455) as a browser on the guest's own localhost would:
// the guest's server sees host and origin localhost:N. Any other address
// is the browser's own WebSocket.
//
// It runs in the page, so it stands alone: nothing of this file is in it
// but base, the service worker's directory, and the port that answers for
// the directory itself, if one does, with the addresses that stay the
// page's own and whether the other ports have addresses (root, own and
// ports of self.roomette).
function shim(base, root, own, ports) {
  const Native = globalThis.WebSocket;
  if (!Native || Native.roomette || !navigator.serviceWorker) return;
  const guest = new RegExp("^" + base.replace(/[.*+?^${}()|[\]\\]/g, "\\$&") + "port/(\\d{1,5})(/.*)?$");
  const encoder = new TextEncoder();
  const text = new TextDecoder();
  const [CONNECTING, OPEN, CLOSING, CLOSED] = [0, 1, 2, 3];
  // How long the guest's server has to answer a close.
  const CLOSE_MS = 3000;

  // Where an address is in the guest: {port, path}, or null for an
  // address that is none of the guest's.
  function target(url) {
    if (url.host === location.host) {
      const there = ports && url.pathname.match(guest);
      if (there) return { port: Number(there[1]), path: (there[2] || "/") + url.search };
      const here = ports && location.pathname.match(guest);
      if (here) return { port: Number(here[1]), path: url.pathname + url.search };
      if (root === null || !url.pathname.startsWith(base) || own.some((prefix) => url.pathname.startsWith(prefix))) return null;
      return { port: root, path: url.pathname.slice(base.length - 1) + url.search };
    }
    if (!["localhost", "127.0.0.1", "[::1]"].includes(url.hostname)) return null;
    const to = Number(url.port || (url.protocol === "wss:" ? 443 : 80));
    return ports || to === root ? { port: to, path: url.pathname + url.search } : null;
  }

  // The service worker's streams, by what was asked.
  const dials = new Map();
  let dialed = 0;
  navigator.serviceWorker.addEventListener("message", (e) => {
    const m = e.data;
    if (!m || m.type !== "roomette:dialed") return;
    const take = dials.get(m.id);
    dials.delete(m.id);
    if (take) take(e.ports[0] || null, m.error);
    else if (e.ports[0]) {
      e.ports[0].postMessage({ type: "close" });
      e.ports[0].close();
    }
  });
  navigator.serviceWorker.startMessages();
  const dial = (port) => new Promise((resolve, reject) => {
    const sw = navigator.serviceWorker.controller;
    if (!sw) return reject(new Error("no service worker has this page"));
    const id = `${Date.now()}-${++dialed}-${Math.random().toString(36).slice(2)}`;
    dials.set(id, (channel, error) => (channel ? resolve(channel) : reject(new Error(error || "no guest"))));
    sw.postMessage({ type: "roomette:dial", id, port });
  });

  const base64 = (bytes) => btoa(String.fromCharCode(...bytes));
  const invalid = (message, name) => new DOMException(`Failed to construct 'WebSocket': ${message}`, name);

  class WebSocket extends EventTarget {
    static roomette = true;
    // The browser's own, which this gives for other addresses, are
    // WebSockets too.
    static [Symbol.hasInstance](v) {
      return v instanceof Native || Function.prototype[Symbol.hasInstance].call(this, v);
    }
    // Those with a stream. A page that goes takes them with it, as it
    // does the browser's own: the guest's server is not told otherwise.
    static #live = new Set();
    static {
      addEventListener("pagehide", () => {
        for (const s of [...WebSocket.#live]) {
          if (s.#state === OPEN) s.#control(8, new Uint8Array([1001 >> 8, 1001 & 0xff]));
          s.#finish(1001, "", true);
        }
      });
    }

    #state = CONNECTING;
    #url;
    #port = null; // the stream, once there is one
    #accept = ""; // what the server's answer has for the key
    #offered = [];
    #head = new Uint8Array(0); // the answer's head, until it is whole
    #upgraded = false;
    #chunks = []; // what came after the head, not parsed yet
    #have = 0;
    #parts = []; // a message's frames so far
    #kind = 0; // and what it is: 1 text, 2 binary
    #ahead = 0; // bytes written that the guest does not have yet
    #later = null; // the sends that wait for a Blob's bytes
    #closeTimer = null;
    #sentClose = false;
    binaryType = "blob";
    protocol = "";
    extensions = "";

    constructor(address, protocols = []) {
      super();
      let url;
      try {
        url = new URL(address, location.href);
      } catch {
        throw invalid(`The URL '${address}' is invalid.`, "SyntaxError");
      }
      if (url.protocol === "http:") url.protocol = "ws:";
      else if (url.protocol === "https:") url.protocol = "wss:";
      if (url.protocol !== "ws:" && url.protocol !== "wss:") throw invalid(`The URL's scheme must be 'ws', 'wss', 'http' or 'https'.`, "SyntaxError");
      if (url.hash) throw invalid("The URL contains a fragment identifier.", "SyntaxError");
      const to = target(url);
      if (!to || !(to.port > 0 && to.port < 65536)) return new Native(address, protocols);
      const offered = typeof protocols === "string" ? [protocols] : [...protocols].map(String);
      if (new Set(offered).size !== offered.length || offered.some((p) => !/^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/.test(p))) {
        throw invalid(`The subprotocol '${offered.join(", ")}' is invalid.`, "SyntaxError");
      }
      this.#url = url.href;
      this.#offered = offered;
      this.#open(to).catch(() => this.#fail());
    }

    get url() {
      return this.#url;
    }
    get readyState() {
      return this.#state;
    }
    get bufferedAmount() {
      return Math.max(0, this.#ahead);
    }

    async #open(to) {
      const key = base64(crypto.getRandomValues(new Uint8Array(16)));
      const digest = await crypto.subtle.digest("SHA-1", encoder.encode(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"));
      this.#accept = base64(new Uint8Array(digest));
      const port = await dial(to.port);
      if (this.#state !== CONNECTING) {
        port.postMessage({ type: "close" });
        port.close();
        return;
      }
      this.#port = port;
      WebSocket.#live.add(this);
      port.onmessage = (e) => {
        try {
          this.#message(e.data);
        } catch {
          this.#fail();
        }
      };
      const host = `localhost:${to.port}`;
      let head = `GET ${to.path} HTTP/1.1\r\nHost: ${host}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n`
        + `Sec-WebSocket-Key: ${key}\r\nSec-WebSocket-Version: 13\r\nOrigin: http://${host}\r\n`;
      if (this.#offered.length) head += `Sec-WebSocket-Protocol: ${this.#offered.join(", ")}\r\n`;
      this.#write(encoder.encode(head + "\r\n"));
    }

    #write(bytes) {
      this.#ahead += bytes.length;
      this.#port.postMessage({ type: "data", data: bytes }, [bytes.buffer]);
    }

    // What the stream's other end says (relay of worker.js).
    #message(m) {
      if (this.#state === CLOSED) return;
      if (m.type === "sent") this.#ahead -= m.n;
      else if (m.type === "data") {
        const data = new Uint8Array(m.data);
        // A WebSocket's messages are the page's as they come.
        this.#port.postMessage({ type: "took", n: data.length });
        if (this.#upgraded) this.#push(data);
        else this.#answer(data);
        this.#frames();
      } else if (m.type === "end" || m.type === "error") {
        // The stream ended without the server's close.
        if (this.#state === CLOSING && this.#sentClose) this.#finish(1006, "", false);
        else this.#fail();
      }
    }

    // The server's answer to the request: 101, and the key's answer.
    #answer(data) {
      const all = new Uint8Array(this.#head.length + data.length);
      all.set(this.#head);
      all.set(data, this.#head.length);
      this.#head = all;
      let end = -1;
      for (let i = 0; i + 3 < all.length; i++) {
        if (all[i] === 13 && all[i + 1] === 10 && all[i + 2] === 13 && all[i + 3] === 10) {
          end = i;
          break;
        }
      }
      if (end < 0) {
        if (all.length > 65536) throw new Error("a head of over 64 KiB");
        return;
      }
      const lines = text.decode(all.subarray(0, end)).split("\r\n");
      const headers = new Map();
      for (const line of lines.slice(1)) {
        const colon = line.indexOf(":");
        if (colon > 0) headers.set(line.slice(0, colon).trim().toLowerCase(), line.slice(colon + 1).trim());
      }
      if (!/^HTTP\/1\.1 101(?: |$)/.test(lines[0]) || (headers.get("upgrade") || "").toLowerCase() !== "websocket"
        || headers.get("sec-websocket-accept") !== this.#accept) {
        throw new Error("not a WebSocket's answer");
      }
      const protocol = headers.get("sec-websocket-protocol") || "";
      if (protocol && !this.#offered.includes(protocol)) throw new Error("a subprotocol that was not offered");
      // No extension was offered.
      if (headers.get("sec-websocket-extensions")) throw new Error("an extension that was not offered");
      this.protocol = protocol;
      this.#upgraded = true;
      this.#head = new Uint8Array(0);
      this.#state = OPEN;
      this.dispatchEvent(new Event("open"));
      if (all.length > end + 4) this.#push(all.subarray(end + 4));
    }

    #push(data) {
      this.#chunks.push(data);
      this.#have += data.length;
    }
    // The first n bytes of what came, which go.
    #take(n) {
      const first = this.#chunks[0];
      this.#have -= n;
      if (first && first.length === n) return this.#chunks.shift();
      if (first && first.length > n) {
        this.#chunks[0] = first.subarray(n);
        return first.subarray(0, n);
      }
      const out = new Uint8Array(n);
      for (let at = 0; at < n;) {
        const c = this.#chunks[0];
        const part = c.subarray(0, n - at);
        out.set(part, at);
        at += part.length;
        if (part.length === c.length) this.#chunks.shift();
        else this.#chunks[0] = c.subarray(part.length);
      }
      return out;
    }

    // The frames that are whole.
    #frames() {
      while (this.#upgraded && this.#state !== CLOSED && this.#have >= 2) {
        let b = this.#peekHeader(2);
        const small = b[1] & 0x7f;
        const header = small === 126 ? 4 : small === 127 ? 10 : 2;
        if (this.#have < header) return;
        b = this.#peekHeader(header);
        const fin = !!(b[0] & 0x80), op = b[0] & 0x0f;
        let length = small;
        if (small === 126) length = (b[2] << 8) | b[3];
        else if (small === 127) {
          const d = new DataView(b.buffer, b.byteOffset, b.byteLength);
          length = d.getUint32(2) * 2 ** 32 + d.getUint32(6);
        }
        // A server's frames are not masked, and no extension has the
        // other bits.
        if (b[0] & 0x70 || b[1] & 0x80 || (op >= 8 && (!fin || length > 125))) return this.#broken(1002);
        if (this.#have < header + length) return;
        this.#take(header);
        this.#frame(fin, op, length ? this.#take(length) : new Uint8Array(0));
      }
    }
    #peekHeader(n) {
      if (this.#chunks[0].length >= n) return this.#chunks[0];
      // A header in pieces: the pieces become one chunk.
      const all = this.#take(this.#have);
      this.#push(all);
      return all;
    }

    #frame(fin, op, payload) {
      switch (op) {
        case 0: case 1: case 2: {
          if ((op === 0) !== (this.#kind !== 0)) return this.#broken(1002);
          if (op) this.#kind = op;
          this.#parts.push(payload);
          if (!fin) return;
          const parts = this.#parts, kind = this.#kind;
          this.#parts = [];
          this.#kind = 0;
          if (this.#state !== OPEN) return;
          let data;
          if (kind === 1) {
            try {
              data = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(parts.length === 1 ? parts[0] : new Uint8Array(joined(parts)));
            } catch {
              return this.#broken(1007);
            }
          } else if (this.binaryType === "arraybuffer") data = joined(parts);
          else data = new Blob(parts);
          this.dispatchEvent(new MessageEvent("message", { data, origin: new URL(this.#url).origin }));
          return;
        }
        case 8: {
          // The server closes, or answers the page's close.
          const code = payload.length >= 2 ? (payload[0] << 8) | payload[1] : 1005;
          let reason = "";
          try {
            reason = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(payload.subarray(2));
          } catch {
            // Without a reason.
          }
          if (!this.#sentClose) this.#control(8, payload.subarray(0, 2));
          this.#finish(code, reason, true);
          return;
        }
        case 9:
          if (this.#state === OPEN) this.#control(10, payload);
          return;
        case 10:
          return;
        default:
          this.#broken(1002);
      }
    }

    // A frame for the server. A client's frames are masked, against
    // caches between the two that take them for HTTP; there are none
    // here, so the mask is the one that changes nothing.
    #control(op, payload) {
      if (op === 8) this.#sentClose = true;
      this.#send(op, payload);
    }
    #send(op, payload) {
      const n = payload.length;
      const header = n < 126 ? 2 : n < 65536 ? 4 : 10;
      const frame = new Uint8Array(header + 4 + n);
      frame[0] = 0x80 | op;
      if (header === 2) frame[1] = 0x80 | n;
      else if (header === 4) {
        frame[1] = 0x80 | 126;
        frame[2] = n >> 8;
        frame[3] = n & 0xff;
      } else {
        frame[1] = 0x80 | 127;
        const d = new DataView(frame.buffer);
        d.setUint32(2, Math.floor(n / 2 ** 32));
        d.setUint32(6, n >>> 0);
      }
      frame.set(payload, header + 4);
      this.#write(frame);
    }

    send(data) {
      if (this.#state === CONNECTING) throw new DOMException("Failed to execute 'send' on 'WebSocket': Still in CONNECTING state.", "InvalidStateError");
      if (this.#state !== OPEN) return;
      // What data is, also where it is another window's.
      const is = Object.prototype.toString.call(data).slice(8, -1);
      const blob = is === "Blob" || is === "File", buffer = is === "ArrayBuffer";
      const op = typeof data === "string" || !(blob || buffer || ArrayBuffer.isView(data)) ? 1 : 2;
      // The bytes as they are now: the page may change its own after.
      const bytes = blob ? null : op === 1 ? encoder.encode(String(data))
        : buffer ? new Uint8Array(data.slice(0))
          : new Uint8Array(data.buffer.slice(data.byteOffset, data.byteOffset + data.byteLength));
      if (!blob && !this.#later) {
        this.#send(op, bytes);
        return;
      }
      // A Blob's bytes come later, and what is sent after it goes after.
      const before = this.#later || Promise.resolve();
      const mine = before.then(() => (blob ? data.arrayBuffer().then((b) => new Uint8Array(b)) : bytes)).then((b) => {
        if (this.#state === OPEN) this.#send(op, b);
      }).catch(() => {}).finally(() => {
        if (this.#later === mine) this.#later = null;
      });
      this.#later = mine;
    }

    close(code, reason) {
      if (code !== undefined && code !== 1000 && !(code >= 3000 && code <= 4999)) {
        throw new DOMException(`Failed to execute 'close' on 'WebSocket': The close code must be either 1000, or between 3000 and 4999. ${code} is neither.`, "InvalidAccessError");
      }
      const why = encoder.encode(reason === undefined ? "" : String(reason));
      if (why.length > 123) throw new DOMException("Failed to execute 'close' on 'WebSocket': The close reason must not be greater than 123 UTF-8 bytes.", "SyntaxError");
      if (this.#state >= CLOSING) return;
      if (this.#state === CONNECTING) {
        this.#state = CLOSING;
        this.#fail();
        return;
      }
      const payload = new Uint8Array(code === undefined ? 0 : 2 + why.length);
      if (code !== undefined) {
        payload[0] = code >> 8;
        payload[1] = code & 0xff;
        payload.set(why, 2);
      }
      const go = () => {
        if (this.#state !== OPEN) return;
        this.#state = CLOSING;
        this.#control(8, payload);
        this.#closeTimer = setTimeout(() => this.#finish(1006, "", false), CLOSE_MS);
      };
      // After what was sent before it.
      if (this.#later) this.#later.then(go);
      else go();
    }

    // The server broke the protocol: it is told so, and the page that
    // the connection failed.
    #broken(code) {
      if (this.#state === OPEN) {
        this.#control(8, new Uint8Array([code >> 8, code & 0xff]));
      }
      this.#fail();
    }
    #fail() {
      if (this.#state === CLOSED) return;
      this.#state = CLOSING;
      this.dispatchEvent(new Event("error"));
      this.#finish(1006, "", false);
    }
    #finish(code, reason, wasClean) {
      if (this.#state === CLOSED) return;
      this.#state = CLOSED;
      clearTimeout(this.#closeTimer);
      WebSocket.#live.delete(this);
      if (this.#port) {
        this.#port.postMessage({ type: "close" });
        this.#port.close();
      }
      this.#chunks = [];
      this.#parts = [];
      this.#ahead = 0;
      this.dispatchEvent(new CloseEvent("close", { code, reason, wasClean }));
    }
  }

  // A message's frames as one ArrayBuffer.
  function joined(parts) {
    if (parts.length === 1 && parts[0].byteOffset === 0 && parts[0].byteLength === parts[0].buffer.byteLength) return parts[0].buffer;
    const all = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
    let at = 0;
    for (const p of parts) {
      all.set(p, at);
      at += p.length;
    }
    return all.buffer;
  }

  for (const [name, value] of Object.entries({ CONNECTING, OPEN, CLOSING, CLOSED })) {
    Object.defineProperty(WebSocket, name, { value, enumerable: true });
    Object.defineProperty(WebSocket.prototype, name, { value, enumerable: true });
  }
  // onopen and the like: a listener that is a property.
  for (const type of ["open", "message", "error", "close"]) {
    const slot = Symbol(type);
    Object.defineProperty(WebSocket.prototype, "on" + type, {
      configurable: true,
      enumerable: true,
      get() {
        return this[slot] || null;
      },
      set(listener) {
        if (this[slot]) this.removeEventListener(type, this[slot]);
        this[slot] = typeof listener === "function" ? listener : null;
        if (this[slot]) this.addEventListener(type, this[slot]);
      },
    });
  }
  globalThis.WebSocket = WebSocket;
}
