// The page: a plain terminal for the console of the guest that the worker
// runs (worker.js). ?mem=MiB sets its memory and ?cmdline= its kernel
// command line; ?sve=0 takes SVE from AArch64 guests, as ROOMETTE_A64_SVE=0
// does on the Go host, and ?x64= sets the level of x86-64 that x86-64
// guests see, v2, v3 or v4 (AVX-512), as ROOMETTE_X64_LEVEL does: v3 if
// not given.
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
  window.scrollTo(0, document.body.scrollHeight);
}

worker.onmessage = (e) => {
  const m = e.data;
  if (m.type === "output") {
    status.textContent = "";
    show(decoder.decode(m.data, { stream: true }));
  } else if (m.type === "exit") status.textContent = `The guest powered off (${m.code}).`;
  else if (m.type === "stats") console.log("translator: " + m.data);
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
  sve: params.get("sve") !== "0",
  x64: params.get("x64") || undefined,
  // Switches of the translators, for measuring: ?loops=0, ?follow=0, ?chain=0.
  options: Object.fromEntries(["loops", "follow", "chain"].filter((k) => params.has(k)).map((k) => [k, params.get(k) !== "0"])),
});

// For scripts that drive the page: roomette.send("ls\r"), roomette.text(),
// and roomette.stats() to log what the translator did.
window.roomette = { send, text: () => text, stats: () => worker.postMessage({ type: "stats" }) };
