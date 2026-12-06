// Times commands in the browser example's guest, in headless Chromium, on
// two pages at once: one that offers AArch64 guests SVE (?sve=1) and one
// that does not (?sve=0). The pages take turns, one command at a time, so
// that what slows the host down slows both:
//
//	go run ./examples/browser -addr 127.0.0.1:8080 &
//	node examples/browser/bench.cjs http://127.0.0.1:8080/ DIR COMMAND...
//
// The files in DIR are added to the guest's initramfs, at its root: with
// the programs that examples/bench/simd/build.sh makes there, a command is
// such as "/simd-arm64-sve dot". BENCH_ROUNDS sets the number of rounds (5
// if not set). Each command's line has its median time on each page, in
// seconds, the second's over the first's, and what it printed first there;
// "failed" for one that exited with another status than 0. Add ?jit=timed
// to the address for what the interpreter ran, of each page, at the end.
const { chromium } = require("playwright");
const fs = require("fs");
const path = require("path");

// archive is the files of dir in cpio's newc format, as the kernel takes
// an initramfs.
function archive(dir) {
  const parts = [];
  let size = 0;
  const add = (name, data, mode) => {
    const fields = [0, mode, 0, 0, 1, 0, data.length, 0, 0, 0, 0, name.length + 1, 0];
    const header = "070701" + fields.map((v) => v.toString(16).padStart(8, "0")).join("") + name + "\0";
    for (const b of [Buffer.from(header), data]) {
      parts.push(b);
      size += b.length;
      const pad = (4 - (size % 4)) % 4;
      parts.push(Buffer.alloc(pad));
      size += pad;
    }
  };
  for (const name of fs.readdirSync(dir).sort()) {
    const file = path.join(dir, name);
    if (fs.statSync(file).isFile()) add(name, fs.readFileSync(file), 0o100755);
  }
  add("TRAILER!!!", Buffer.alloc(0), 0);
  return Buffer.concat(parts);
}

// run runs cmd in the shell of page, and gives its time in milliseconds,
// its exit status and the first line that it printed. k makes its marker.
function run(page, cmd, k) {
  return page.evaluate(
    ({ cmd, k }) =>
      new Promise((resolve) => {
        const marker = new RegExp(`bench${k}=(\\d+) ([^\\n]*)\\n`);
        const screen = document.getElementById("screen");
        const start = performance.now();
        const seen = new MutationObserver(() => {
          const m = marker.exec(window.roomette.text().slice(-4000));
          if (!m) return;
          seen.disconnect();
          resolve({ ms: performance.now() - start, status: Number(m[1]), out: m[2] });
        });
        seen.observe(screen, { childList: true, characterData: true, subtree: true });
        window.roomette.send(`r=$(${cmd} 2>&1); echo "bench${k}=$? $r"\r`);
      }),
    { cmd, k },
  );
}

const median = (v) => [...v].sort((a, b) => a - b)[v.length >> 1];

(async () => {
  const [url, dir, ...commands] = process.argv.slice(2);
  if (!dir || !commands.length) {
    console.error("usage: node bench.cjs URL DIR COMMAND...");
    process.exit(2);
  }
  const rounds = Number(process.env.BENCH_ROUNDS || 5);
  const files = archive(dir);
  const browser = await chromium.launch();
  const configs = ["0", "1"];
  const pages = [];
  try {
    for (const sve of configs) {
      const page = await browser.newPage();
      const stats = [];
      page.on("console", (m) => (m.text().startsWith("translator: ") ? stats.push(m.text().slice(12)) : null));
      page.on("pageerror", (e) => console.log(`sve=${sve}: page error: ${e.message}`));
      await page.route("**/bench.cpio", (route) => route.fulfill({ body: files, contentType: "application/octet-stream" }));
      const u = new URL(url);
      u.searchParams.set("sve", sve);
      u.searchParams.set("initrd", "bench.cpio");
      await page.goto(u.href);
      pages.push({ sve, page, stats, times: commands.map(() => []), outs: commands.map(() => new Set()) });
    }
    for (const p of pages) {
      await p.page.waitForFunction(() => window.roomette && /base .*# $/.test(window.roomette.text()), null, { timeout: 600000, polling: 500 });
    }
    let k = 0;
    for (let r = 0; r < rounds; r++) {
      for (const [i, cmd] of commands.entries()) {
        // Each page first in every other round.
        for (const p of r % 2 ? [...pages].reverse() : pages) {
          const { ms, status, out } = await run(p.page, cmd, k++);
          p.times[i].push(ms / 1000);
          p.outs[i].add(status ? "failed" : out);
        }
      }
      console.error(`round ${r + 1} of ${rounds}`);
    }
    const width = Math.max(...commands.map((c) => c.length));
    console.log(`${"".padEnd(width)}  ${configs.map((s) => `sve=${s}`.padStart(8)).join("  ")}  ratio`);
    for (const [i, cmd] of commands.entries()) {
      const [a, b] = pages.map((p) => median(p.times[i]));
      const outs = pages.map((p) => [...p.outs[i]].join(" | "));
      console.log(`${cmd.padEnd(width)}  ${a.toFixed(3).padStart(8)}  ${b.toFixed(3).padStart(8)}  ${(b / a).toFixed(3)}  ${outs.join("  /  ")}`);
    }
    if (url.includes("jit=timed")) {
      for (const p of pages) {
        await p.page.evaluate(() => window.roomette.stats());
        await p.page.waitForTimeout(500);
        const a64 = JSON.parse(p.stats.at(-1) || "{}").a64 || {};
        const top = Object.entries(a64.Untranslated || {}).sort((x, y) => y[1] - x[1]).slice(0, 12);
        console.log(`sve=${p.sve}: ${a64.Interpreted} runs of the interpreter, ${a64.Steps} steps; most often at`);
        for (const [word, n] of top) console.log(`  ${Number(word).toString(16).padStart(8, "0")} ${n}`);
      }
    }
  } finally {
    await browser.close();
  }
})().catch((e) => {
  console.error(e.message);
  process.exit(1);
});
