// Boots the browser example in headless Chromium, runs a command in its
// shell, reads the random numbers of its virtio-rng device, times a loop of
// the shell's and one of an x86-64 program that it writes with printf, and
// prints the console:
//
//	go run ./examples/browser -addr 127.0.0.1:8080 &
//	node examples/browser/e2e.cjs http://127.0.0.1:8080/
//
// Add ?jit=0 to the address to time the interpreters alone, or ?jit=timed
// to have the translators measure their times.
const { chromium } = require("playwright");

// x86Program is a static x86-64 executable that sums i*i for i below n and
// prints "ok", as a printf command that writes it to path.
function x86Program(n, path) {
  const code = [
    0x31, 0xc0, // xor eax, eax
    0x31, 0xc9, // xor ecx, ecx
    0x48, 0x89, 0xca, // loop: mov rdx, rcx
    0x48, 0x0f, 0xaf, 0xd1, // imul rdx, rcx
    0x48, 0x01, 0xd0, // add rax, rdx
    0x48, 0xff, 0xc1, // inc rcx
    0x48, 0x81, 0xf9, n & 0xff, (n >> 8) & 0xff, (n >> 16) & 0xff, (n >> 24) & 0xff, // cmp rcx, n
    0x72, 0xea, // jb loop
    0xbf, 1, 0, 0, 0, // mov edi, 1
    0x48, 0x8d, 0x35, 21, 0, 0, 0, // lea rsi, [rip + msg]
    0xba, 3, 0, 0, 0, // mov edx, 3
    0xb8, 1, 0, 0, 0, // mov eax, 1 (write)
    0x0f, 0x05, // syscall
    0xb8, 60, 0, 0, 0, // mov eax, 60 (exit)
    0x31, 0xff, // xor edi, edi
    0x0f, 0x05, // syscall
    0x6f, 0x6b, 0x0a, // msg: "ok\n"
  ];
  const size = 120 + code.length;
  const b = Buffer.alloc(size);
  b.set([0x7f, 0x45, 0x4c, 0x46, 2, 1, 1, 0]);
  b.writeUInt16LE(2, 16); // ET_EXEC
  b.writeUInt16LE(0x3e, 18); // x86-64
  b.writeUInt32LE(1, 20);
  b.writeBigUInt64LE(0x400078n, 24); // entry
  b.writeBigUInt64LE(64n, 32); // program headers
  b.writeUInt16LE(64, 52);
  b.writeUInt16LE(56, 54);
  b.writeUInt16LE(1, 56);
  b.writeUInt32LE(1, 64); // PT_LOAD
  b.writeUInt32LE(5, 68); // R X
  b.writeBigUInt64LE(0x400000n, 80);
  b.writeBigUInt64LE(0x400000n, 88);
  b.writeBigUInt64LE(BigInt(size), 96);
  b.writeBigUInt64LE(BigInt(size), 104);
  b.writeBigUInt64LE(0x1000n, 112);
  b.set(code, 120);
  const octal = [...b].map((v) => "\\" + v.toString(8).padStart(3, "0")).join("");
  return `printf '${octal}' > ${path} && chmod +x ${path} && ${path}`;
}

(async () => {
  const url = process.argv[2] || "http://127.0.0.1:8080/";
  const browser = await chromium.launch();
  const page = await browser.newPage();
  page.on("console", (m) => console.log("page:", m.text()));
  page.on("pageerror", (e) => console.log("page error:", e.message));
  const start = Date.now();
  const lap = (what) => console.log(`${((Date.now() - start) / 1000).toFixed(1)} s: ${what}`);
  await page.goto(url);
  try {
    await page.waitForFunction(() => window.roomette && /base .*# $/.test(window.roomette.text()), null, { timeout: 600000, polling: 500 });
    lap("the shell's prompt");
    await page.evaluate(() => window.roomette.send("uname -m; echo answer=$((6 * 7))\r"));
    await page.waitForFunction(() => window.roomette.text().includes("answer=42"), null, { timeout: 300000, polling: 500 });
    lap("the command's output");
    await page.evaluate(() => window.roomette.send("echo hwrng=$(head -c 64 /dev/hwrng | wc -c)\r"));
    await page.waitForFunction(() => window.roomette.text().includes("hwrng=64"), null, { timeout: 300000, polling: 500 });
    lap("64 bytes of the browser's random numbers");
    await page.evaluate(() => window.roomette.send("i=0; while [ $i -lt 20000 ]; do i=$((i+1)); done; echo loop=$i\r"));
    await page.waitForFunction(() => window.roomette.text().includes("loop=20000"), null, { timeout: 600000, polling: 100 });
    lap("a loop of 20000 in the shell");
    await page.evaluate((cmd) => window.roomette.send(cmd + " && echo x86=done\r"), x86Program(3000000, "/tmp/x86"));
    await page.waitForFunction(() => window.roomette.text().includes("x86=done"), null, { timeout: 600000, polling: 100 });
    lap("an x86-64 program's loop of 3000000");
    await page.evaluate(() => window.roomette.stats());
    await page.waitForTimeout(500);
  } finally {
    console.log("---- console ----\n" + (await page.evaluate(() => window.roomette ? window.roomette.text() : "")).slice(-4000));
    console.log("---- status: " + (await page.evaluate(() => document.getElementById("status").textContent)));
    await browser.close();
  }
})().catch((e) => {
  console.error(e.message);
  process.exit(1);
});
