// The page: a plain terminal for the console of the guest that the worker
// runs (worker.js), and the guest's TCP ports in a frame or a window of
// their own (sw.js). ?mem=MiB sets its memory and ?cmdline= its kernel
// command line.
const screen = document.getElementById("screen");
const status = document.getElementById("status");
const params = new URLSearchParams(location.search);
const worker = new Worker("worker.js");
const decoder = new TextDecoder();
let text = "";

// What the console prints, without its terminal control sequences: a
// carriage return, a backspace and a newline are all this draws.
function show(s) {
  s = s.replace(/\x1b\[[0-9;?]*[A-Za-z]|\x1b[()][0-9A-Za-z]|\x1b[=>78]/g, "");
  for (const ch of s) {
    if (ch === "\r") continue;
    if (ch === "\b") text = text.slice(0, -1);
    else if (ch === "\x07") continue;
    else text += ch;
  }
  if (text.length > 200000) text = text.slice(-150000);
  screen.textContent = text;
  screen.scrollTop = screen.scrollHeight;
}

// The guest's ports: the service worker serves /port/N/ from port N of the
// guest, over a stream that it asks this page for and that the worker
// connects. The page lists the ports that the guest's programs listen on.
const portList = document.getElementById("ports");
const view = document.getElementById("view");
const frame = document.getElementById("frame");
let guestPorts = [];
const served = "serviceWorker" in navigator
  ? navigator.serviceWorker.register("sw.js").then(() => navigator.serviceWorker.ready)
  : Promise.reject(new Error("this browser has no service workers here"));
served.catch((err) => console.error("the guest's ports: " + err.message));
if ("serviceWorker" in navigator) {
  navigator.serviceWorker.onmessage = (e) => {
    if (e.data && e.data.type === "connect") worker.postMessage({ type: "connect", port: e.data.port }, [e.ports[0]]);
  };
}

function showPorts(tcp) {
  guestPorts = [...tcp].sort((a, b) => a - b);
  portList.replaceChildren(...guestPorts.map((port) => {
    const b = document.createElement("button");
    b.textContent = port;
    b.title = `Open localhost:${port} of the guest`;
    b.onclick = () => openPort(port);
    return b;
  }));
}

// openPort shows port of the guest in the frame.
async function openPort(port) {
  try {
    await served;
  } catch (err) {
    status.textContent = "Error: " + err.message;
    return;
  }
  const at = `/port/${port}/`;
  document.getElementById("address").textContent = `localhost:${port} of the guest, at ${at}`;
  document.getElementById("window").href = at;
  frame.src = at;
  view.hidden = false;
  // The terminal is narrower now: its end in sight again.
  screen.scrollTop = screen.scrollHeight;
}
document.getElementById("reload").onclick = () => frame.contentWindow.location.reload();
document.getElementById("close").onclick = () => {
  view.hidden = true;
  frame.src = "about:blank";
  screen.scrollTop = screen.scrollHeight;
};

worker.onmessage = (e) => {
  const m = e.data;
  if (m.type === "output") {
    status.textContent = "";
    show(decoder.decode(m.data, { stream: true }));
  } else if (m.type === "exit") status.textContent = `The guest powered off (${m.code}).`;
  else if (m.type === "stats") console.log("translator: " + m.data);
  else if (m.type === "ports") showPorts(m.tcp);
  else if (m.type === "error") {
    status.textContent = "Error: " + m.message.split("\n")[0];
    console.error(m.message);
  }
};

function send(data) {
  worker.postMessage({ type: "input", data });
}

const keys = { Enter: "\r", Backspace: "\x7f", Tab: "\t", Escape: "\x1b", ArrowUp: "\x1b[A", ArrowDown: "\x1b[B", ArrowRight: "\x1b[C", ArrowLeft: "\x1b[D", Home: "\x1b[H", End: "\x1b[F", Delete: "\x1b[3~" };
document.addEventListener("keydown", (e) => {
  if (e.metaKey) return;
  let data = keys[e.key];
  if (!data && e.ctrlKey && e.key.length === 1) data = String.fromCharCode(e.key.toUpperCase().charCodeAt(0) & 31);
  else if (!data && e.key.length === 1 && !e.ctrlKey && !e.altKey) data = e.key;
  if (data) {
    e.preventDefault();
    send(data);
  }
});
document.addEventListener("paste", (e) => send(e.clipboardData.getData("text").replace(/\n/g, "\r")));

worker.postMessage({
  type: "start",
  memoryMiB: Number(params.get("mem") || 256),
  cmdline: params.get("cmdline") || undefined,
  jit: params.get("jit") === "0" ? false : params.get("jit") || true,
  hot: Number(params.get("hot") || 0),
  spec: Number(params.get("spec") ?? -1),
  // Switches of the translators, for measuring: ?loops=0, ?follow=0, ?chain=0.
  options: Object.fromEntries(["loops", "follow", "chain"].filter((k) => params.has(k)).map((k) => [k, params.get(k) !== "0"])),
});

// For scripts that drive the page: roomette.send("ls\r"), roomette.text(),
// roomette.stats() to log what the translator did, roomette.ports() for
// the TCP ports that the guest listens on and roomette.open(8080) to show
// one in the frame.
window.roomette = {
  send, text: () => text, stats: () => worker.postMessage({ type: "stats" }),
  ports: () => guestPorts, open: openPort,
};
