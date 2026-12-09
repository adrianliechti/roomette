// The service worker of sw.js, with a page that serves a guest and a guest
// that answers, both of this file: which requests are the guest's, of
// which port and at what path, what the guest's server is sent, and what
// becomes of its answer.
//
//	cd browser && node --test
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

const source = readFileSync(new URL("../sw.js", import.meta.url), "utf8");
const ORIGIN = "https://page.example";
const encoder = new TextEncoder();
const decoder = new TextDecoder();

// worker runs sw.js for a scope, with what its script said first (config).
// clients are the origin's windows, by their IDs: "host" is the page that
// runs the guest, unless serving is false. serve is the guest's server:
// what it answers to {port, method, path, headers, body}, as the bytes of
// an HTTP response or their text.
function worker(t, { scope = "/", config, clients = {}, serving = true, serve } = {}) {
  const listeners = {};
  const guestEnds = [];
  const w = { asked: [], requests: [] };
  serve ||= ({ port, method, path }) => text(`${port} ${method} ${path}`);

  // The guest's end of a stream: a request, and then its answer.
  const play = (port, channel) => {
    let got = new Uint8Array(0);
    let answered = false;
    channel.onmessage = ({ data: m }) => {
      if (m.type === "close") return channel.close();
      if (m.type !== "data" || answered) return;
      got = new Uint8Array([...got, ...new Uint8Array(m.data)]);
      const all = decoder.decode(got);
      const end = all.indexOf("\r\n\r\n");
      if (end < 0) return;
      const [first, ...lines] = all.slice(0, end).split("\r\n");
      const headers = Object.fromEntries(lines.map((l) => [l.slice(0, l.indexOf(":")).toLowerCase(), l.slice(l.indexOf(":") + 2)]));
      const body = all.slice(end + 4);
      if (body.length < Number(headers["content-length"] || 0)) return;
      answered = true;
      const [method, path] = first.split(" ");
      const request = { port, method, path, headers, body };
      w.asked.push(`${port} ${method} ${path}`);
      w.requests.push(request);
      const answer = serve(request);
      for (const part of Array.isArray(answer) ? answer : [answer]) {
        const data = typeof part === "string" ? encoder.encode(part) : part;
        channel.postMessage({ type: "data", data }, [data.buffer]);
      }
      channel.postMessage({ type: "end" });
    };
  };

  const say = (data, ports = []) => queueMicrotask(() => listeners.message({ data, ports, source: { id: "host" }, waitUntil() {} }));
  const host = {
    id: "host",
    url: new URL("vm/", ORIGIN + scope).href,
    postMessage(m) {
      if (m.type !== "roomette:connect") return;
      if (!serving) return say({ type: "roomette:none", id: m.id });
      const { port1, port2 } = new MessageChannel();
      guestEnds.push(port2);
      play(m.port, port2);
      say({ type: "roomette:stream", id: m.id }, [port1]);
    },
  };
  const windows = [host, ...Object.entries(clients).map(([id, url]) => ({ id, url: new URL(url, ORIGIN).href, postMessage() {} }))];

  // A Response that redirects to an address of the worker's, as a service
  // worker's does.
  class Answer extends Response {
    static redirect(to, status) {
      return Response.redirect(new URL(to, ORIGIN), status);
    }
  }
  const self = {
    registration: { scope: ORIGIN + scope },
    roomette: config,
    addEventListener: (type, listener) => (listeners[type] = listener),
    skipWaiting() {},
    clients: {
      claim() {},
      matchAll: async () => windows,
      get: async (id) => windows.find((c) => c.id === id),
    },
  };
  new Function("self", "location", "fetch", "Response", source)(self, new URL(ORIGIN + scope), async () => new Response("the network"), Answer);
  t.after(() => guestEnds.forEach((end) => end.close()));

  // fetch is the worker's answer to a request, or null for a request that
  // it leaves to the browser.
  w.fetch = async (path, { referrer = "", mode = "cors", method = "GET", destination = "", headers = {}, body = "", client = "" } = {}) => {
    let answer = null;
    listeners.fetch({
      request: {
        url: new URL(path, ORIGIN).href,
        referrer: referrer && new URL(referrer, ORIGIN).href,
        mode, method, destination,
        headers: new Headers(headers),
        arrayBuffer: async () => encoder.encode(body).buffer,
      },
      clientId: client,
      respondWith: (response) => (answer = response),
    });
    return answer;
  };
  // took is the guest's requests since it was last called.
  w.took = () => w.asked.splice(0);
  return w;
}

// An HTTP response of the guest's with a body of text.
const text = (body, { status = "200 OK", type = "text/plain", headers = [] } = {}) =>
  [`HTTP/1.1 ${status}`, `Content-Type: ${type}`, `Content-Length: ${encoder.encode(body).length}`, ...headers, "", body].join("\r\n");

const navigate = { mode: "navigate", destination: "document" };

test("an address of a port is that port's of the guest", async (t) => {
  const w = worker(t, { scope: "/app/" });
  const res = await w.fetch("/app/port/8080/index.html?x=1", { headers: { accept: "text/html", cookie: "kept" } });
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "8080 GET /index.html?x=1");
  const { headers } = w.requests[0];
  assert.deepEqual(
    [headers.host, headers.connection, headers["accept-encoding"], headers.accept, headers.cookie],
    ["localhost:8080", "close", "identity", "text/html", "kept"],
  );
  // The port alone is its directory.
  const directory = await w.fetch("/app/port/8080?x=1");
  assert.deepEqual([directory.status, directory.headers.get("location")], [302, `${ORIGIN}/app/port/8080/?x=1`]);
  // Not a port, not the scope's, and another origin's.
  assert.equal(await w.fetch("/app/port/70000/"), null);
  assert.equal(await w.fetch("/app/index.html"), null);
  assert.equal(await w.fetch("https://other.example/app/port/8080/"), null);
  assert.deepEqual(w.took(), ["8080 GET /index.html?x=1"]);
});

test("a root-relative address of a page of the guest's is its port's", async (t) => {
  const w = worker(t, { scope: "/app/", clients: { guest: "/app/port/8080/", other: "/app/elsewhere.html" } });
  // By the referrer: a page's script, and where a window goes.
  assert.equal(await (await w.fetch("/style.css?v=2", { referrer: "/app/port/8080/index.html" })).text(), "8080 GET /style.css?v=2");
  const page = await w.fetch("/about.html?from=root", { referrer: "/app/port/8080/index.html", ...navigate });
  assert.deepEqual([page.status, page.headers.get("location")], [302, `${ORIGIN}/app/port/8080/about.html?from=root`]);
  // By the client, where the referrer does not say: the first time and
  // from then on.
  assert.equal(await (await w.fetch("/image.png", { referrer: "/style.css", client: "guest" })).text(), "8080 GET /image.png");
  assert.equal(await (await w.fetch("/font.woff", { client: "guest" })).text(), "8080 GET /font.woff");
  // A page that is none of the guest's: its requests are the browser's,
  // which the worker knows after the first.
  assert.equal(await (await w.fetch("/own.js", { client: "other" })).text(), "the network");
  assert.equal(await w.fetch("/own.js", { client: "other" }), null);
  assert.deepEqual(w.took(), ["8080 GET /style.css?v=2", "8080 GET /image.png", "8080 GET /font.woff"]);
});

test("the guest's server sees its own origin", async (t) => {
  const w = worker(t, { scope: "/app/" });
  await w.fetch("/app/port/8080/api", { method: "POST", body: "a=1", referrer: "/app/port/8080/form.html?q", headers: { origin: ORIGIN, "content-type": "text/plain" } });
  const { headers, body } = w.requests[0];
  assert.deepEqual(
    [headers.origin, headers.referer, headers["content-length"], headers["content-type"], body],
    ["http://localhost:8080", "http://localhost:8080/form.html", "3", "text/plain", "a=1"],
  );
  // A form that another site's page sends a window here with is not sent
  // on; this origin's is.
  w.took();
  const form = { method: "POST", body: "a=1", ...navigate };
  assert.equal((await w.fetch("/app/port/8080/api", { ...form, referrer: "https://other.example/" })).status, 403);
  assert.equal((await w.fetch("/app/port/8080/api", form)).status, 403);
  assert.deepEqual(w.took(), []);
  assert.equal((await w.fetch("/app/port/8080/api", { ...form, referrer: "/app/port/8080/form.html" })).status, 200);
  assert.equal((await w.fetch("/app/port/8080/page", { ...navigate, referrer: "https://other.example/" })).status, 200);
  assert.deepEqual(w.took(), ["8080 POST /api", "8080 GET /page"]);
});

test("a redirect of the guest's goes to its address here", async (t) => {
  let location;
  const w = worker(t, { scope: "/app/", serve: () => text("", { status: "302 Found", headers: [`Location: ${location}`] }) });
  const to = async (where) => {
    location = where;
    return (await w.fetch("/app/port/8080/from")).headers.get("location");
  };
  assert.equal(await to("/next?a=1"), "/app/port/8080/next?a=1");
  assert.equal(await to("http://localhost:8091/there?from=8090#top"), "/app/port/8091/there?from=8090#top");
  assert.equal(await to("http://127.0.0.1/"), "/app/port/80/");
  assert.equal(await to("next"), "next");
  assert.equal(await to("//other.example/"), "//other.example/");
  assert.equal(await to("https://other.example/x"), "https://other.example/x");
});

test("a page of the guest's has the script for its WebSockets first", async (t) => {
  let answer;
  const w = worker(t, { scope: "/app/", serve: () => answer });
  const html = "<!doctype html>\n<html lang=\"en\">\n<head>\n<title>t</title></head><body><header>h</header></body></html>";
  const script = "<script src=\"/app/port/ws.js\"></script>";
  answer = text(html, { type: "text/html; charset=utf-8" });
  const page = await w.fetch("/app/port/8080/", navigate);
  assert.equal(await page.text(), html.replace("<head>", `<head>${script}`));
  assert.equal(page.headers.get("content-length"), null);
  // Not what a script of a page asks for, and not what is no HTML.
  assert.equal(await (await w.fetch("/app/port/8080/")).text(), html);
  answer = text(html);
  assert.equal(await (await w.fetch("/app/port/8080/", navigate)).text(), html);
  // In pieces, with a policy's nonce, and without a head.
  const policy = "Content-Security-Policy: script-src 'nonce-abc123' 'strict-dynamic'";
  const [head, body] = text("", { type: "text/html", headers: [policy, "Transfer-Encoding: chunked"] }).split("Content-Length: 0\r\n").join("").split("\r\n\r\n");
  const chunk = (s) => `${encoder.encode(s).length.toString(16)}\r\n${s}\r\n`;
  answer = [`${head}\r\n\r\n${body}${chunk("<!doctype html><html><he")}`, chunk("ad><title>t</title></head>"), `${chunk("<p>text</p>")}0\r\n\r\n`];
  assert.equal(await (await w.fetch("/app/port/8080/", navigate)).text(),
    "<!doctype html><html><head><script src=\"/app/port/ws.js\" nonce=\"abc123\"></script><title>t</title></head><p>text</p>");
  answer = text("<!DOCTYPE html><p>no head</p>", { type: "text/html" });
  assert.equal(await (await w.fetch("/app/port/8080/", navigate)).text(), `<!DOCTYPE html>${script}<p>no head</p>`);
  // The script itself.
  const shim = await w.fetch("/app/port/ws.js");
  assert.match(shim.headers.get("content-type"), /^text\/javascript/);
  assert.match(await shim.text(), /^\(function shim\(base, root, own, ports\) \{[^]*\}\)\("\/app\/", null, \[\], true\);\n$/);
});

test("the guest's answer is the response", async (t) => {
  let answer;
  const w = worker(t, { scope: "/app/", serve: () => answer });
  const get = async (method = "GET") => {
    const res = await w.fetch("/app/port/8080/", { method });
    return [res.status, res.statusText, await res.text()];
  };
  answer = "HTTP/1.1 201 Made\r\nTransfer-Encoding: chunked\r\nSet-Cookie: a=b\r\n\r\n5;x=y\r\nhello\r\n1\r\n \r\n5\r\nguest\r\n0\r\n\r\n";
  assert.deepEqual(await get(), [201, "Made", "hello guest"]);
  answer = ["HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 200 OK\r\nContent-Le", "ngth: 5\r\n\r\nhel", "lo and more"];
  assert.deepEqual(await get(), [200, "OK", "hello"]);
  answer = "HTTP/1.0 200 OK\r\n\r\nuntil the end";
  assert.deepEqual(await get(), [200, "OK", "until the end"]);
  // Without a body, whatever the head says of one.
  for (const status of [204, 205, 304]) {
    answer = `HTTP/1.1 ${status} None\r\nContent-Length: 5\r\n\r\n`;
    assert.deepEqual(await get(), [status, "None", ""]);
  }
  answer = text("hello");
  assert.deepEqual(await get("HEAD"), [200, "OK", ""]);
  // What is no answer.
  answer = "SSH-2.0-OpenSSH\r\n\r\n";
  assert.deepEqual((await get()).slice(0, 2), [502, ""]);
  answer = "";
  assert.match((await get())[2], /nothing answered/);
  answer = "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nshort";
  await assert.rejects(get(), /5 bytes short/);
});

test("without a page that serves a guest", async (t) => {
  const w = worker(t, { scope: "/app/", serving: false });
  assert.equal((await w.fetch("/app/port/8080/", navigate)).status, 503);
  const home = worker(t, { scope: "/app/", serving: false, config: { home: "index.html" } });
  const page = await home.fetch("/app/port/8080/", navigate);
  assert.deepEqual([page.status, page.headers.get("location")], [302, `${ORIGIN}/app/index.html`]);
  // A frame and a script of a page are told.
  assert.equal((await home.fetch("/app/port/8080/", { mode: "navigate", destination: "iframe" })).status, 503);
  assert.equal((await home.fetch("/app/port/8080/")).status, 503);
});

test("a port of the guest that is the scope's root", async (t) => {
  let answer;
  const w = worker(t, {
    config: { root: 8080, own: ["vm/", "/roomette/"], home: "vm/" },
    clients: { rooted: "/index.html", nine: "/port/9000/" },
    serve: (request) => answer || text(`${request.port} ${request.method} ${request.path}`),
  });
  const got = async (...args) => (await w.fetch(...args))?.text() ?? null;
  // The scope's addresses are the root's, at their own paths: for a
  // window, for a page of the root's, and for the page that runs the guest.
  assert.equal(await got("/", navigate), "8080 GET /");
  assert.equal(await got("/a/b.html?c=d", navigate), "8080 GET /a/b.html?c=d");
  assert.equal(await got("/app.js", { referrer: "/index.html", client: "rooted" }), "8080 GET /app.js");
  assert.equal(await got("/app.css", { client: "rooted" }), "8080 GET /app.css");
  assert.equal(await got("/app.css", { client: "rooted" }), "8080 GET /app.css");
  assert.equal(await got("/api/status", { referrer: "/vm/", client: "host" }), "8080 GET /api/status");
  assert.equal(await got("/api/status", { referrer: "/vm/", client: "host" }), "8080 GET /api/status");
  // But not the page's own.
  assert.equal(await got("/vm/", navigate), null);
  assert.equal(await got("/vm/app.js", { referrer: "/index.html", client: "rooted" }), null);
  assert.equal(await got("/roomette/worker.js", { referrer: "/vm/", client: "host" }), null);
  // The other ports have their addresses, and their pages their own
  // root-relative ones.
  assert.equal(await got("/port/9000/x"), "9000 GET /x");
  assert.equal(await got("/style.css", { referrer: "/port/9000/", client: "nine" }), "9000 GET /style.css");
  assert.equal(await got("/image.png", { client: "nine" }), "9000 GET /image.png");
  // The referrer that the root's server sees is its own.
  await got("/next", { referrer: "/a/b.html?c=d", client: "rooted" });
  assert.equal(w.requests.at(-1).headers.referer, "http://localhost:8080/a/b.html");
  // Its redirects stay at the root, and those to another port go there.
  const to = async (location) => {
    answer = text("", { status: "302 Found", headers: [`Location: ${location}`] });
    return (await w.fetch("/from", navigate)).headers.get("location");
  };
  assert.equal(await to("/login?next=/"), "/login?next=/");
  assert.equal(await to("http://localhost:8080/login"), "/login");
  assert.equal(await to("http://localhost:9000/there"), "/port/9000/there");
  // The script of its pages knows.
  assert.match(await got("/port/ws.js"), /\}\)\("\/", 8080, \["\/vm\/","\/roomette\/"\], true\);\n$/);
});

test("a root that is the guest's only port", async (t) => {
  let answer;
  const w = worker(t, {
    config: { root: 8080, own: ["vm/"], ports: false },
    serve: (request) => answer || text(`${request.port} ${request.method} ${request.path}`),
  });
  // port/N/ is a path of the root's like any other.
  assert.equal(await (await w.fetch("/port/9000/x", navigate)).text(), "8080 GET /port/9000/x");
  assert.equal(await (await w.fetch("/style.css", { referrer: "/port/9000/x" })).text(), "8080 GET /style.css");
  // And a redirect to another port leads nowhere here.
  answer = text("", { status: "302 Found", headers: ["Location: http://localhost:9000/there"] });
  assert.equal((await w.fetch("/from", navigate)).headers.get("location"), "http://localhost:9000/there");
  answer = text("", { status: "302 Found", headers: ["Location: http://localhost:8080/here"] });
  assert.equal((await w.fetch("/from", navigate)).headers.get("location"), "/here");
});

test("a root below the origin's own", async (t) => {
  const w = worker(t, { scope: "/app/", config: { root: 8080, own: ["vm/"] }, clients: { rooted: "/app/index.html" } });
  const got = async (...args) => (await w.fetch(...args))?.text() ?? null;
  assert.equal(await got("/app/index.html", navigate), "8080 GET /index.html");
  assert.equal(await got("/app/app.js", { client: "rooted" }), "8080 GET /app.js");
  // What is outside the scope is not the guest's, whoever asks, and
  // however often.
  assert.equal(await got("/outside.js", { referrer: "/app/index.html", client: "rooted" }), null);
  assert.equal(await got("/outside.js", { client: "rooted" }), null);
  assert.equal(await got("/outside.js", { client: "rooted" }), null);
  assert.equal(await got("/outside.html", navigate), null);
  assert.deepEqual(w.took(), ["8080 GET /index.html", "8080 GET /app.js"]);
});
