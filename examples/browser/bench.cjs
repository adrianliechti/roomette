// Times commands in the shell of the browser example, in headless Chromium:
//
//	go run ./examples/browser -files DIR &
//	node examples/browser/bench.cjs [-rounds N] QUERY COMMAND [QUERY COMMAND ...]
//
// Each QUERY COMMAND pair is a case: the command, such as one of a program
// that -files put in the initramfs, in the page of that query, such as
// '?jit=0' or '?jit=timed' ('&data=0' leaves the page's disk out). Each
// query's page boots once, and every round runs each case once, one at a
// time, so that the cases share the machine alike. The time of a case is
// from typing its command to seeing what it prints after it, so it
// includes the shell's. ROOMETTE_URL is the server's address,
// http://127.0.0.1:8080/ if not set.
//
// It prints what each command printed in the first round, each case's
// least and median time, and then the translators' statistics of each page.
const { chromium } = require("playwright");

(async () => {
  const args = process.argv.slice(2);
  let rounds = 5;
  if (args[0] === "-rounds") rounds = Number(args.splice(0, 2)[1]);
  if (!(rounds >= 1) || args.length === 0 || args.length % 2 !== 0) {
    console.error("usage: bench.cjs [-rounds N] QUERY COMMAND [QUERY COMMAND ...]");
    process.exit(2);
  }
  const cases = [];
  for (let i = 0; i < args.length; i += 2) cases.push({ query: args[i], command: args[i + 1], times: [] });
  const base = process.env.ROOMETTE_URL || "http://127.0.0.1:8080/";
  const browser = await chromium.launch();
  const pages = new Map();
  try {
    await Promise.all([...new Set(cases.map((c) => c.query))].map(async (query) => {
      const page = await browser.newPage();
      page.on("console", (m) => m.text().startsWith("translator: ") ? (page.stats = m.text()) : console.log(`page ${query}: ${m.text()}`));
      page.on("pageerror", (e) => console.log(`page ${query} error: ${e.message}`));
      pages.set(query, page);
      await page.goto(new URL(query, base).href);
      await page.waitForFunction(() => window.roomette && /base .*# $/.test(window.roomette.text()), null, { timeout: 600000, polling: 500 });
    }));
    let n = 0;
    for (let r = 0; r < rounds; r++) {
      for (const c of cases) {
        const page = pages.get(c.query);
        n++;
        const before = await page.evaluate(() => window.roomette.text().length);
        const start = performance.now();
        // The shell prints the marker, which its echo of the line does not have.
        await page.evaluate(([cmd, n]) => window.roomette.send(`${cmd}; echo @@$((${n}))@@\r`), [c.command, n]);
        await page.waitForFunction((n) => window.roomette.text().includes(`@@${n}@@`), n, { timeout: 0, polling: 10 });
        c.times.push(performance.now() - start);
        if (r === 0) {
          const t = (await page.evaluate(() => window.roomette.text())).slice(before);
          const out = t.slice(t.indexOf("\n", t.indexOf(`$((${n}))@@`)) + 1, t.indexOf(`@@${n}@@`));
          console.log(`${c.query} ${c.command}: ${out.trimEnd()}`);
        }
      }
    }
    const width = Math.max(...cases.map((c) => (c.query + " " + c.command).length));
    console.log(`${"case".padEnd(width)}  ${"least".padStart(10)}  ${"median".padStart(10)}`);
    for (const c of cases) {
      const t = c.times.slice().sort((a, b) => a - b);
      const ms = (v) => (v.toFixed(0) + " ms").padStart(10);
      console.log(`${(c.query + " " + c.command).padEnd(width)}  ${ms(t[0])}  ${ms(t[(t.length - 1) >> 1])}`);
    }
    for (const [query, page] of pages) {
      await page.evaluate(() => window.roomette.stats());
      await page.waitForTimeout(500);
      console.log(`${query} ${page.stats || "translator: none"}`);
    }
  } finally {
    await browser.close();
  }
})().catch((e) => {
  console.error(e.message);
  process.exit(1);
});
