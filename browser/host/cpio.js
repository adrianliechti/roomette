// Files for the kernel's initramfs, as an archive (cpio's newc format)
// that goes after the kernel's own: Linux takes archives one after the
// other and leaves the files of the earlier ones in place.

const encoder = new TextEncoder();

// archive makes the archive of files, a Map or an object of names and
// contents (a Uint8Array or a string): each an executable file, and a name
// that ends in a slash a directory, as the Go host's Config.InitFiles.
export function archive(files) {
  const parts = [];
  let length = 0;
  const pad = () => {
    if (length % 4) {
      parts.push(new Uint8Array(4 - length % 4));
      length += 4 - length % 4;
    }
  };
  const add = (name, data, mode) => {
    const hex = [0, mode, 0, 0, 1, 0, data.length, 0, 0, 0, 0, encoder.encode(name).length + 1, 0];
    const head = encoder.encode("070701" + hex.map((v) => v.toString(16).padStart(8, "0")).join("") + name + "\0");
    parts.push(head);
    length += head.length;
    pad();
    parts.push(data);
    length += data.length;
    pad();
  };
  const entries = files instanceof Map ? [...files] : Object.entries(files);
  for (const [name, data] of entries.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))) {
    if (name.endsWith("/")) add(name.slice(0, -1), new Uint8Array(0), 0o040755);
    else add(name, typeof data === "string" ? encoder.encode(data) : data, 0o100755);
  }
  add("TRAILER!!!", new Uint8Array(0), 0);
  const all = new Uint8Array(length);
  let at = 0;
  for (const p of parts) all.set(p, (at += p.length) - p.length);
  return all;
}

// join puts archives one after the other, each at a multiple of 4 bytes.
export function join(archives) {
  const at = [];
  let length = 0;
  for (const a of archives) {
    length = (length + 3) & ~3;
    at.push(length);
    length += a.length;
  }
  const all = new Uint8Array(length);
  archives.forEach((a, i) => all.set(a, at[i]));
  return all;
}
