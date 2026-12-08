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
// What does not go: WebSockets, which a service worker does not see, and
// cookies, which a service worker can neither read nor set. A response's
// body is the guest's as it sent it, so the request asks for no content
// encoding.

// The directory that the scope is, and an address of the guest's in it:
// port/8080/index.html is /index.html of port 8080.
const BASE = new URL(self.registration.scope).pathname.replace(/[^/]*$/, "");
const GUEST = new RegExp("^" + BASE.replace(/[.*+?^${}()|[\]\\]/g, "\\$&") + "port/(\\d{1,5})(/.*)?$");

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

// The guest's port that an address of this origin names, or null.
function portOf(address) {
  try {
    const url = new URL(address);
    const m = url.origin === location.origin && url.pathname.match(GUEST);
    const port = m && Number(m[1]);
    return port > 0 && port < 65536 ? port : null;
  } catch {
    return null;
  }
}

self.addEventListener("fetch", (event) => {
  const req = event.request;
  const url = new URL(req.url);
  if (url.origin !== location.origin) return;
  const m = url.pathname.match(GUEST);
  if (m) {
    const port = Number(m[1]);
    if (!(port > 0 && port < 65536)) return;
    // port/8080 is the directory, where relative addresses resolve.
    if (!m[2]) event.respondWith(Response.redirect(`${BASE}port/${port}/${url.search}`, 302));
    else event.respondWith(guest(port, m[2] + url.search, req));
    return;
  }
  // A root-relative address of a page of the guest's.
  const from = portOf(req.referrer);
  if (from !== null) {
    // A page goes where its relative addresses resolve as the guest's.
    if (req.mode === "navigate") event.respondWith(Response.redirect(`${BASE}port/${from}${url.pathname}${url.search}`, 302));
    else event.respondWith(guest(from, url.pathname + url.search, req));
    return;
  }
  // A page of the guest's whose referrer does not say so: a stylesheet's
  // images, or a page without referrers. Which pages are the guest's is
  // remembered, so that the others' requests are the browser's own again
  // after their first.
  const known = event.clientId ? asked.get(event.clientId) : null;
  if (known === null) return;
  if (known !== undefined) {
    event.respondWith(guest(known, url.pathname + url.search, req));
    return;
  }
  event.respondWith((async () => {
    const client = await self.clients.get(event.clientId);
    const port = client ? portOf(client.url) : null;
    if (asked.size >= 1000) asked.clear();
    asked.set(event.clientId, port);
    return port !== null ? guest(port, url.pathname + url.search, req) : fetch(req);
  })());
});

// The guest's port that each client's page is of, or null, by the
// client's ID, for as long as the service worker runs.
const asked = new Map();

// guest answers a request with what port of the guest answers for path.
async function guest(port, path, req) {
  const stream = await dial(port);
  if (!stream) return failure(503, `No page serves a guest here: open the <a href="${BASE}">page that runs it</a>, and then this again.`);
  const body = req.method === "GET" || req.method === "HEAD" ? null : new Uint8Array(await req.arrayBuffer());
  const host = `localhost:${port}`;
  let head = `${req.method} ${path} HTTP/1.1\r\nHost: ${host}\r\nConnection: close\r\nAccept-Encoding: identity\r\n`;
  for (const [name, value] of req.headers) if (!HOP.has(name)) head += `${name}: ${value}\r\n`;
  // The guest's server sees its own origin, as for a browser on its host.
  const referrer = portOf(req.referrer) === port ? new URL(req.referrer).pathname.replace(GUEST, "$2") : null;
  if (referrer !== null) head += `Referer: http://${host}${referrer || "/"}\r\n`;
  if (body) head += `Origin: http://${host}\r\nContent-Length: ${body.length}\r\n`;
  head += "\r\n";

  stream.write(encoder.encode(head));
  if (body && body.length) stream.write(body);
  try {
    return await response(stream, port, req.method);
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
  // The clients come in the order that they last had the focus in.
  const all = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
  const pages = all.filter((c) => portOf(c.url) === null);
  const last = pages.find((c) => hosts.has(c.id));
  let channel = last ? await ask([last], port, 1000) : null;
  if (!channel) channel = await ask(pages.filter((c) => c !== last), port, ANSWER_MS);
  return channel && reader(channel);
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
    for (const page of pages) page.postMessage({ type: "roomette:connect", id, port });
  });
}

self.addEventListener("message", (event) => {
  const m = event.data;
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
// gives what the guest sent, a chunk at a time, and null at its end.
function reader(port) {
  const chunks = [];
  let done = false, error = null, wake = null;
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
      if (chunks.length) return chunks.shift();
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
// Response's stream reads it.
async function response(stream, port, method) {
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
    const empty = method === "HEAD" || code === 204 || code === 304;
    const parts = chunks(buf, stream, empty ? "none" : chunked ? "chunked" : length >= 0 ? "length" : "eof", length);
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

// relocate has a redirect of the guest's go to its port here: a
// root-relative address, or one of the guest's own localhost and port.
function relocate(location, port) {
  if (location.startsWith("/") && !location.startsWith("//")) return `${BASE}port/${port}${location}`;
  try {
    const url = new URL(location);
    if (url.protocol === "http:" && ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname) && Number(url.port || 80) === port) {
      return `${BASE}port/${port}${url.pathname}${url.search}${url.hash}`;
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
