// The page: a plain terminal for the console of a guest that Roomette's
// SDK boots (roomette/roomette.js), the guest's TCP ports in a frame or a
// window of their own, and a disk that outlasts the page.
//
// The address says what the guest is: ?mem=MiB its memory, ?cmdline= its
// kernel command line, ?data=NAME the disk of the browser's private file
// system (OPFS) that it mounts at /data ("data" if not given, and none
// with ?data=0), ?image=ADDRESS an image for a read-only second disk, and
// ?jit=0 the interpreters alone.
import { boot, disks } from "./roomette/roomette.js";

const screen = document.getElementById("screen");
const status = document.getElementById("status");
const params = new URLSearchParams(location.search);
const decoder = new TextDecoder();
let vm = null;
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

// The console's window is as many columns and rows as the terminal shows.
function size() {
  const probe = document.getElementById("probe").getBoundingClientRect();
  const style = getComputedStyle(screen);
  const width = screen.clientWidth - parseFloat(style.paddingLeft) - parseFloat(style.paddingRight);
  const height = screen.clientHeight - parseFloat(style.paddingTop) - parseFloat(style.paddingBottom);
  return [Math.max(20, Math.floor(width / (probe.width / 10))), Math.max(5, Math.floor(height / probe.height))];
}
let resizing = null;
function fit() {
  clearTimeout(resizing);
  resizing = setTimeout(() => vm && vm.resize(...size()), 100);
}
addEventListener("resize", fit);

// The guest's ports: the service worker (sw.js) serves port/N/ from port
// N of the guest. The page lists the ports that the guest's programs
// listen on, and shows one in the frame.
const portList = document.getElementById("ports");
const view = document.getElementById("view");
const frame = document.getElementById("frame");
let served = null;

function showPorts(tcp) {
  portList.replaceChildren(...tcp.map((port) => {
    const b = document.createElement("button");
    b.textContent = port;
    b.title = `Open localhost:${port} of the guest`;
    b.onclick = () => openPort(port);
    return b;
  }));
}

async function openPort(port) {
  let at;
  try {
    at = (await served).url(port);
  } catch (err) {
    status.textContent = "Error: " + err.message;
    return;
  }
  document.getElementById("address").textContent = `localhost:${port} of the guest, at ${new URL(at).pathname}`;
  document.getElementById("window").href = at;
  frame.src = at;
  view.hidden = false;
  // The terminal is narrower now: its end in sight again.
  screen.scrollTop = screen.scrollHeight;
  fit();
}
document.getElementById("reload").onclick = () => frame.contentWindow.location.reload();
document.getElementById("close").onclick = () => {
  view.hidden = true;
  frame.src = "about:blank";
  screen.scrollTop = screen.scrollHeight;
  fit();
};

// The guest's disks: the data disk, which the base shell mounts at /data
// and which is there again when the page is, and an image if the address
// or the user has one.
const dataDisk = params.get("data") ?? "data";
const diskList = document.getElementById("disks");
const forget = document.getElementById("forget");
const mib = (n) => (n / 2 ** 20).toFixed(n < 10 * 2 ** 20 ? 1 : 0) + " MiB";

function showDisks(all) {
  diskList.textContent = all.map((d) => `/dev/${d.device} ${d.name} (${mib(d.size)}${d.readOnly ? ", read-only" : ""}${
    d.stored ? `, ${mib(d.stored)} stored` : ""})`).join(", ");
  forget.hidden = !all.some((d) => d.name === dataDisk && !d.readOnly);
}

// start boots a guest, in place of the one that runs: with image, a File,
// as its second disk.
async function start(image) {
  if (vm) await vm.terminate();
  text = "";
  screen.textContent = "";
  status.textContent = "Starting…";
  showPorts([]);
  showDisks([]);
  // The files that the server adds to the initramfs (its -files).
  const added = await fetch("files.cpio").then((r) => (r.ok ? r.arrayBuffer() : null), () => null);
  const images = image ? [{ blob: image }] : params.get("image") ? [{ url: params.get("image") }] : [];
  const [columns, rows] = size();
  const guest = (data) => boot({
    memory: Number(params.get("mem") || 256),
    cmdline: params.get("cmdline") || undefined,
    archives: added && added.byteLength ? [added] : [],
    disks: [...data, ...images],
    columns, rows,
    jit: params.get("jit") === "0" ? false : params.get("jit") || true,
    translator: {
      hot: Number(params.get("hot") || 0),
      spec: Number(params.get("spec") ?? -1),
      // Switches of the translators, for measuring: ?loops=0, ?follow=0, ?chain=0.
      ...Object.fromEntries(["loops", "follow", "chain"].filter((k) => params.has(k)).map((k) => [k, params.get(k) !== "0"])),
    },
  });
  let note = "";
  try {
    try {
      vm = await guest(dataDisk === "0" ? [] : [{ opfs: dataDisk, format: "data" }]);
    } catch (err) {
      // Without the data disk, if that is what is wrong: another page of
      // the browser may have it, or the browser no place for it.
      if (dataDisk === "0" || err.disk !== 0) throw err;
      note = `No /data: ${err.message}.`;
      vm = await guest([]);
    }
  } catch (err) {
    vm = null;
    status.textContent = "Error: " + err.message;
    console.error(err);
    return;
  }
  status.textContent = note;
  showDisks(vm.disks);
  const machine = vm;
  machine.addEventListener("output", (e) => show(decoder.decode(e.data, { stream: true })));
  machine.addEventListener("ports", (e) => showPorts(e.data));
  machine.addEventListener("exit", (e) => (status.textContent = `The guest powered off (${e.data}).`));
  machine.addEventListener("error", (e) => {
    status.textContent = "Error: " + e.data.message;
    console.error(e.data);
  });
  served = machine.serve();
  served.catch((err) => console.error("the guest's ports: " + err.message));
}

document.getElementById("image").onchange = (e) => {
  if (e.target.files[0]) start(e.target.files[0]);
  e.target.value = "";
};
forget.onclick = async () => {
  if (!confirm(`Forget what the guest keeps in /data (the disk "${dataDisk}")?`)) return;
  if (vm) await vm.terminate();
  vm = null;
  await disks.remove(dataDisk);
  start();
};

function send(data) {
  if (vm) vm.write(data);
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

// For scripts that drive the page: roomette.send("ls\r"), roomette.text(),
// roomette.stats() to log what the translator did, roomette.ports() for
// the TCP ports that the guest listens on, roomette.open(8080) to show one
// in the frame, roomette.start(image) to boot again, roomette.vm for the
// guest's Machine and roomette.disks for the SDK's disks.
window.roomette = {
  send, text: () => text, ports: () => (vm ? vm.ports : []), open: openPort, start, disks,
  stats: async () => {
    const s = vm && await vm.stats();
    console.log("translator: " + (s ? JSON.stringify(s) : "none"));
  },
  get vm() {
    return vm;
  },
};

start();
