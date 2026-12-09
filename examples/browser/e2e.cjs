// Boots the browser example in headless Chromium, runs a command in its
// shell, reads the random numbers of its virtio-rng device, echoes a key
// typed while the kernel reads /dev/urandom, times a loop of the shell's
// and one of an x86-64 program that it writes with printf, shows the pages
// of a web server of the guest's in the page's frame, and prints the
// console. Then what the SDK has besides (../../browser): the console's
// size, streams to the guest's TCP ports and to its AF_VSOCK sockets, a
// disk in the browser's private file system that is there again after the
// page is loaded again and that a second page cannot have, an image as a
// read-only disk, and a guest of the SDK alone, with files of its own in
// its initramfs and a disk in memory:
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

// webServer is a web server of the guest's, as lines for its shell: BusyBox
// nc runs a script for each connection, which answers with a file of
// /tmp/www. Its page has a root-relative stylesheet, a relative link and a
// root-relative one, which the page's service worker brings to its port.
const webServer = String.raw`mkdir -p /tmp/www
cat > /tmp/www/index.html <<'EOF'
<link rel="stylesheet" href="/style.css"><h1>hello from the guest</h1>
<a id="relative" href="about.html">about</a> <a id="root" href="/about.html?from=root">about</a>
EOF
echo 'h1 { color: rgb(1, 2, 3); }' > /tmp/www/style.css
echo '<h1>about the guest</h1>' > /tmp/www/about.html
cat > /tmp/serve <<'EOF'
#!/bin/sh
read -r method path proto
while IFS= read -r l; do case "$l" in ""|"$(printf '\r')") break;; esac; done
f="/tmp/www$(echo "$path" | sed 's/?.*//')"
[ -d "$f" ] && f="$f/index.html"
case "$f" in *.css) t=text/css;; *) t=text/html;; esac
if [ -f "$f" ]; then
  printf 'HTTP/1.1 200 OK\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n' "$t" "$(wc -c < "$f")"
  cat "$f"
else
  printf 'HTTP/1.1 404 Not Found\r\nContent-Length: 10\r\n\r\nnot found\n'
fi
EOF
chmod +x /tmp/serve; nc -lk -p 8080 -e /tmp/serve &`;

// run types a command at the page's shell and waits for what it prints
// after it, which is returned: the lines before the marker that the shell
// prints once the command ended.
let commands = 0;
async function run(page, command) {
  const n = ++commands;
  const before = await page.evaluate(() => window.roomette.text().length);
  await page.evaluate(([command, n]) => window.roomette.send(`${command}; echo @@$((${n}))@@\r`), [command, n]);
  await page.waitForFunction((n) => window.roomette.text().includes(`@@${n}@@`), n, { timeout: 120000, polling: 50 });
  const t = (await page.evaluate(() => window.roomette.text())).slice(before);
  return t.slice(t.indexOf("\n", t.indexOf(`$((${n}))@@`)) + 1, t.indexOf(`@@${n}@@`)).trim();
}

const prompt = (page) => page.waitForFunction(() => window.roomette && /base .*# $/.test(window.roomette.text()), null, { timeout: 60000, polling: 100 });

function expect(what, got, want) {
  const ok = want instanceof RegExp ? want.test(got) : got === want;
  if (!ok) throw new Error(`${what}: ${JSON.stringify(got)}, not ${want instanceof RegExp ? want : JSON.stringify(want)}`);
}

// sdk checks what the SDK does besides the console and the ports' pages,
// in the page whose guest serves port 8080.
async function sdk(page, browser, url, lap) {
  // The console's window, which the guest's programs are told of.
  await page.evaluate(() => window.roomette.vm.resize(100, 30));
  expect("the console's size", await run(page, "sleep 0.3; stty size"), "30 100");
  lap("a console of 100 columns and 30 rows");

  // A stream to a TCP port of the guest: a request by hand, whose end the
  // guest's server reads before it answers. all is the text that a stream
  // has until its end, or the error that ends it.
  await page.evaluate(() => {
    window.all = async (readable) => {
      const decoder = new TextDecoder();
      let text = "";
      for (const reader = readable.getReader(); ;) {
        const { value, done } = await reader.read();
        if (done) return text;
        text += decoder.decode(value, { stream: true });
      }
    };
  });
  const about = await page.evaluate(async () => {
    const { readable, writable } = window.roomette.vm.connect(8080);
    const w = writable.getWriter();
    await w.write("GET /about.html HTTP/1.1\r\nHost: localhost\r\n\r\n");
    await w.close();
    return window.all(readable);
  });
  expect("a stream to port 8080", about, /^HTTP\/1\.1 200 OK\r\n[^]*about the guest/);
  const closed = await page.evaluate(() => window.all(window.roomette.vm.connect(8081).readable).catch((err) => "error: " + err.message));
  expect("a stream to a port that nothing listens on", closed, /^(error: .*port 8081.*)?$/);
  // And to a program of the guest that listens on an AF_VSOCK socket.
  await run(page, `kwbox vsock listen -d 7000 -- /bin/sh -c 'read -r line; echo "heard $line on $(uname -m)"'`);
  const heard = await page.evaluate(async () => {
    const { readable, writable } = window.roomette.vm.connect(7000, { vsock: true });
    const w = writable.getWriter();
    await w.write("the page\n");
    await w.close();
    return window.all(readable);
  });
  expect("a stream to the guest's socket 7000", heard, "heard the page on aarch64\n");
  const nobody = await page.evaluate(() => window.all(window.roomette.vm.connect(7001, { vsock: true }).readable).catch((err) => err.message));
  expect("a stream to a socket that nothing listens on", nobody, /nothing of the guest listens on port 7001/);
  lap("streams to a TCP port and to a socket of the guest");

  // The data disk: ext4 at /data, in a file of the browser's private file
  // system that is far smaller than the disk.
  const token = `kept-${Date.now()}`;
  expect("the data disk", await run(page, "grep -c ' /data ext4 rw' /proc/mounts"), "1");
  await run(page, `echo ${token} > /data/note; dd if=/dev/urandom of=/data/blob bs=1M count=3 2>/dev/null; sync`);
  const sum = await run(page, "md5sum < /data/blob");
  const disk = await page.evaluate(() => window.roomette.vm.disks[0]);
  expect("the data disk's description", JSON.stringify([disk.device, disk.name, disk.size, disk.readOnly, disk.format]), JSON.stringify(["vda", "data", 4 * 2 ** 30, false, "sparse"]));
  // What the guest says of the disk and what the file system says of
  // its file are the same.
  const stored = async () => {
    const [guest, file] = await page.evaluate(async () => [(await window.roomette.vm.usage())[0], (await window.roomette.disks.list()).find((d) => d.name === "data")]);
    expect("the file of the data disk", file.stored, guest.stored);
    return guest.stored;
  };
  const full = await stored();
  if (!(full > 3 << 20 && full < 64 << 20)) throw new Error(`the data disk takes ${full} bytes with 3 MiB in it`);
  lap(`a data disk of 4 GiB in a file of ${(full / 2 ** 20).toFixed(1)} MiB`);

  // A second page cannot have the disk, and boots without it.
  const second = await page.context().newPage();
  await second.goto(url);
  await prompt(second);
  expect("a second page's status", await second.evaluate(() => document.getElementById("status").textContent), /^No \/data: disk 0 \(data\): another page or guest has the disk open/);
  expect("a second page's disks", await second.evaluate(() => window.roomette.vm.disks.length), 0);
  await second.close();
  lap("a second page, without the disk that the first has");

  // The page again: the disk is as the guest left it.
  await page.reload();
  await prompt(page);
  expect("the status", await page.evaluate(() => document.getElementById("status").textContent), "");
  expect("the note after the page was loaded again", await run(page, "cat /data/note"), token);
  expect("the blob after the page was loaded again", await run(page, "md5sum < /data/blob"), sum);
  // What the guest deletes, the file gives back.
  await run(page, "rm /data/blob; sync; fstrim /data; sync");
  const less = await stored();
  if (!(less < full - (2 << 20))) throw new Error(`the data disk takes ${less} bytes after 3 MiB were deleted, and took ${full}`);
  lap(`the data disk after the page was loaded again, and ${(less / 2 ** 20).toFixed(1)} MiB once its 3 MiB were deleted`);

  // An image as a second disk, read-only: each sector says which it is.
  await page.evaluate(async () => {
    const image = new Uint8Array(2048 * 512);
    for (let i = 0; i < 2048; i++) new TextEncoder().encodeInto(`sector ${i}\n`, image.subarray(i * 512));
    await window.roomette.start(new File([image], "sectors.img"));
  });
  await prompt(page);
  expect("the image's sector", await run(page, "dd if=/dev/vdb bs=512 skip=1234 count=1 2>/dev/null | head -n 1"), "sector 1234");
  expect("the image's size and whether it is read-only", await run(page, "cat /sys/block/vdb/size /sys/block/vdb/ro | tr '\\n' ' '"), "2048 1");
  expect("the note beside the image", await run(page, "cat /data/note"), token);
  lap("an image as a read-only second disk");

  // A guest of the SDK alone, beside the page's: its own first program, a
  // word more on the kernel's command line, a disk in memory that it
  // writes to, and its exit.
  const own = await page.evaluate(async () => {
    const { boot } = await import("./roomette/roomette.js");
    const init = `#!/bin/busybox sh
export PATH=/bin
mount -t devtmpfs devtmpfs /dev
mount -t proc proc /proc
mount -t sysfs sysfs /sys
echo "init: $(cat /greeting) $(grep -o 'sdk\\.[a-z]*=[0-9]*' /proc/cmdline) $(stty size < /dev/console)"
echo written | dd of=/dev/vda bs=512 seek=9 conv=notrunc 2>/dev/null
echo "init: disk $(cat /sys/block/vda/size) $(dd if=/dev/vda bs=512 skip=9 count=1 2>/dev/null | head -n 1) $(dd if=/dev/vda bs=512 skip=3 count=1 2>/dev/null | head -c 5)"
exec poweroff -f
`;
    const image = new Uint8Array(64 * 512);
    image.set(new TextEncoder().encode("third"), 3 * 512);
    const vm = await boot({
      memory: 96, files: { init, greeting: "hello", "empty/": null }, append: "sdk.flag=1",
      disks: [{ data: image }], columns: 132, rows: 43,
    });
    // After boot resolved: the console's output from before is kept.
    let text = "";
    const decoder = new TextDecoder();
    vm.addEventListener("output", (e) => (text += decoder.decode(e.data, { stream: true })));
    const code = await vm.exited;
    return { code, lines: text.split("\n").filter((l) => l.startsWith("init: ")).map((l) => l.trim()), kernel: text.includes("Linux version"), memory: vm.memory };
  });
  expect("a guest of the SDK alone", JSON.stringify(own), JSON.stringify({ code: 0, lines: ["init: hello sdk.flag=1 43 132", "init: disk 64 written third"], kernel: true, memory: 96 }));
  // An image that the page stores is a disk as it is: the guest writes
  // to it in place, and the next guest reads what the last one wrote.
  const image = await page.evaluate(async () => {
    const { boot, disks } = await import("./roomette/roomette.js");
    const guest = async (script) => {
      const init = `#!/bin/busybox sh\nexport PATH=/bin\nmount -t devtmpfs devtmpfs /dev\n${script}\nexec poweroff -f\n`;
      const vm = await boot({ memory: 96, files: { init }, disks: [{ opfs: "image" }] });
      let text = "";
      vm.addEventListener("output", (e) => (text += new TextDecoder().decode(e.data)));
      await vm.exited;
      return [vm.disks[0].format, vm.disks[0].size, ...text.split("\n").filter((l) => l.startsWith("init: ")).map((l) => l.trim())];
    };
    const bytes = new Uint8Array(64 * 512);
    bytes.set(new TextEncoder().encode("imported\n"), 5 * 512);
    await disks.import("image", new Blob([bytes]));
    const first = await guest(`echo "init: $(dd if=/dev/vda bs=512 skip=5 count=1 2>/dev/null | head -n 1)"; echo changed | dd of=/dev/vda bs=512 seek=6 conv=notrunc,fsync 2>/dev/null`);
    const second = await guest(`echo "init: $(dd if=/dev/vda bs=512 skip=6 count=1 2>/dev/null | head -n 1)"`);
    const list = await disks.list();
    await disks.remove("image");
    return { first, second, list: list.filter((d) => d.name === "image") };
  });
  expect("an image that the page stored", JSON.stringify(image), JSON.stringify({ first: ["raw", 32768, "init: imported"], second: ["raw", 32768, "init: changed"], list: [{ name: "image", stored: 32768 }] }));
  // One that cannot start says why.
  const refused = await page.evaluate(async () => {
    const { boot } = await import("./roomette/roomette.js");
    const why = [];
    for (const options of [{ memory: 32 }, { disks: [{ opfs: "data", format: "data" }] }, { disks: [{ opfs: "none", readOnly: true }] }, { kernel: new Uint8Array(8) }]) {
      why.push(await boot(options).then(() => "booted", (err) => `${err.message} [${err.disk}]`));
    }
    return why;
  });
  expect("a guest of 32 MiB", refused[0], /memory of 32 MiB: it must be from 64 to 3968/);
  expect("a guest with a disk that is open", refused[1], /^disk 0 \(data\): another page or guest has the disk open.* \[0\]$/);
  expect("a guest with a read-only disk that is not there", refused[2], /^disk 0 \(none\): there is no such disk.* \[0\]$/);
  expect("a guest with a kernel that is none", refused[3], /./);
  lap("guests of the SDK alone: its own init and a disk in memory, an image that the page stored, and four that cannot start");

  // The disk is gone when the page forgets it.
  await page.evaluate(async () => {
    await window.roomette.vm.terminate();
    await window.roomette.disks.remove("data");
  });
  expect("the disks after the data disk was removed", JSON.stringify(await page.evaluate(() => window.roomette.disks.list())), "[]");
  lap("the guest terminated and its disk removed");
}

(async () => {
  const url = process.argv[2] || "http://127.0.0.1:8080/";
  const browser = await chromium.launch();
  const page = await (await browser.newContext()).newPage();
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
    // A key typed while a program reads /dev/urandom, 64 MiB a call, each of
    // which stays in the kernel for a fifth of a second or more: the
    // terminal echoes it before the reads are done, since the kernel lets
    // the page's worker take its input every 20 ms there too.
    const before = await page.evaluate(() => window.roomette.text().length);
    await page.evaluate(() => window.roomette.send("dd if=/dev/urandom of=/dev/null bs=64M count=12 2>/dev/null; echo reads$((40 + 2))\r"));
    await page.waitForTimeout(300);
    const typed = Date.now();
    await page.evaluate(() => window.roomette.send("Q"));
    await page.waitForFunction((b) => window.roomette.text().slice(b).includes("Q"), before, { timeout: 120000, polling: 10 });
    const echo = Date.now() - typed;
    const over = await page.evaluate((b) => window.roomette.text().slice(b).includes("reads42"), before);
    await page.waitForFunction((b) => window.roomette.text().slice(b).includes("reads42"), before, { timeout: 120000, polling: 50 });
    // The shell takes the key for its next line: rubbed out.
    await page.evaluate(() => window.roomette.send("\x15"));
    if (over || echo > 500) throw new Error(`a key typed during reads in the kernel echoed after ${echo} ms${over ? ", once they were done" : ""}`);
    lap(`a key echoed ${echo} ms after it was typed, while the kernel read /dev/urandom`);
    await page.evaluate(() => window.roomette.send("i=0; while [ $i -lt 20000 ]; do i=$((i+1)); done; echo loop=$i\r"));
    await page.waitForFunction(() => window.roomette.text().includes("loop=20000"), null, { timeout: 600000, polling: 100 });
    lap("a loop of 20000 in the shell");
    await page.evaluate((cmd) => window.roomette.send(cmd + " && echo x86=done\r"), x86Program(3000000, "/tmp/x86"));
    await page.waitForFunction(() => window.roomette.text().includes("x86=done"), null, { timeout: 600000, polling: 100 });
    lap("an x86-64 program's loop of 3000000");
    await page.evaluate((lines) => window.roomette.send(lines.replace(/\n/g, "\r") + "\r"), webServer);
    await page.waitForFunction(() => window.roomette.ports().includes(8080), null, { timeout: 120000, polling: 200 });
    lap("port 8080 of the guest, listening");
    await page.evaluate(() => window.roomette.open(8080));
    const frame = page.frameLocator("#frame");
    await frame.locator("h1", { hasText: "hello from the guest" }).waitFor({ timeout: 120000 });
    // The stylesheet comes after the page.
    let color;
    for (let tries = 0; tries < 100 && color !== "rgb(1, 2, 3)"; tries++) {
      await page.waitForTimeout(tries ? 50 : 0);
      color = await frame.locator("h1").evaluate((h) => getComputedStyle(h).color);
    }
    if (color !== "rgb(1, 2, 3)") throw new Error(`the guest's root-relative stylesheet: color ${color}`);
    lap("the guest's page and its stylesheet in the frame");
    await frame.locator("#relative").click();
    await frame.locator("h1", { hasText: "about the guest" }).waitFor({ timeout: 120000 });
    await frame.locator("body").evaluate(() => history.back());
    await frame.locator("#root").click();
    await frame.locator("h1", { hasText: "about the guest" }).waitFor({ timeout: 120000 });
    const at = await page.locator("#frame").evaluate((f) => f.contentWindow.location.pathname + f.contentWindow.location.search);
    if (at !== "/port/8080/about.html?from=root") throw new Error(`the guest's root-relative link went to ${at}`);
    lap("the guest's relative and root-relative links");
    const missing = await page.locator("#frame").evaluate((f) => f.contentWindow.fetch("/nothing").then((r) => r.status));
    const closed = await page.locator("#frame").evaluate((f) => f.contentWindow.fetch("/port/8081/").then((r) => r.status));
    if (missing !== 404 || closed !== 502) throw new Error(`a missing page: ${missing}, a closed port: ${closed}`);
    lap("a missing page (404) and a closed port (502)");
    await page.evaluate(() => window.roomette.stats());
    await page.waitForTimeout(500);
    await sdk(page, browser, url, lap);
  } finally {
    console.log("---- console ----\n" + (await page.evaluate(() => window.roomette ? window.roomette.text() : "")).slice(-4000));
    console.log("---- status: " + (await page.evaluate(() => document.getElementById("status").textContent)));
    await browser.close();
  }
})().catch((e) => {
  console.error(e.message);
  process.exit(1);
});
