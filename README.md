# Roomette

Roomette runs a Linux guest inside a Go process. It compiles a WebAssembly build of upstream Linux to native code at startup. Guest applications are ordinary ARM64 and x86-64 Linux binaries. By default Roomette translates their instructions into host code one block at a time. Both architectures work on ARM64 and x86-64 hosts using only Go and assembly, without cgo, a hypervisor or a helper process.

```go
err := roomette.Run(ctx, roomette.Config{
	Kernel:    roomette.Bundle,
	Console:   os.Stdout,
	InitFiles: map[string][]byte{"init": []byte(script)},
})
```

## Install

Roomette requires Go 1.27.4 or later.

```sh
go get github.com/adrianliechti/roomette
```

The embedded kernel and initramfs add about 8.9 MiB to the executable.

## Usage

```go
package main

import (
	"context"
	"log"
	"os"

	"github.com/adrianliechti/roomette"
)

const script = `#!/bin/busybox sh
echo "hello from $(/bin/busybox uname -srm)"
exec /bin/busybox poweroff -f
`

func main() {
	err := roomette.Run(context.Background(), roomette.Config{
		Kernel:    roomette.Bundle,
		Console:   os.Stdout,
		InitFiles: map[string][]byte{"init": []byte(script)},
	})
	if err != nil {
		log.Fatal(err)
	}
}
```

```
hello from Linux 7.4.0+ aarch64
```

`Run` blocks until the guest powers off or the context is cancelled. If the guest ends another way it returns an `*ExitError`, whose `Code` says how: `ExitHalt` when it halts, which is how a guest reports failure, `ExitRestart` when it restarts, and `ExitPanic` when its kernel panics. A fault of the kernel's own code is an error that starts with `kernel:`.

| Field | Purpose |
| --- | --- |
| `Kernel` | The kernel to boot. `Bundle` is the embedded release, and `KernelBytes(path)` loads another build. `Bundle32` is the kernel for a browser: for one CPU and with 32-bit addresses, which a WebAssembly engine runs faster; it reaches 4 GiB of memory. |
| `InitFiles` | Executable files added to the initramfs. A name ending in `/` creates a directory. |
| `Console` | Receives the guest console: the kernel log and whatever PID 1 prints. |
| `ConsoleInput` | Optional. What the guest's programs read from the console, as if typed at a terminal; it waits until the guest runs its first program. `Console` is never read from. |
| `Disks` | Files attached as block devices `/dev/vda`, `/dev/vdb` and so on. |
| `Network` | The guest's optional `eth0` from `NewNetwork` or [`NewNetworkWithPolicy`](#outbound-access). |
| `Certificates` | Optional. Certificate authorities (`[]*x509.Certificate`) for the guest to trust besides its distribution's. `HostCertificates()` gives those that the host trusts, such as a company's root for a proxy that inspects TLS. See [Proxies and certificates](#proxies-and-certificates). |
| `Loopback` | Shares the host's `localhost` with the guest's, in both directions, for TCP and UDP. Needs a network with `NetworkDefault`. See [Shared localhost](#shared-localhost). |
| `Sockets` | The guest's `AF_VSOCK` sockets, from `vsock.New`: streams between guest programs and this process with no network between them. See [Sockets](#sockets). |
| `Shares` | File systems of the host, such as a directory, that the guest mounts with `mount -t virtiofs`. See [Shared directories](#shared-directories). |
| `Memory` | The guest's memory in bytes, a multiple of 64 KiB from 64 MiB to 128 GiB. 0 means 3 GiB. Only the pages the guest touches take host memory, on Linux in huge pages of 2 MiB where the system has them free (which makes a guest that fills its memory a fifth faster), and those that it frees go back to the host within seconds. When the host's own memory runs short, it takes back what else the guest can spare, mostly its page cache, and the guest takes memory again as it needs it: below a tenth of the system's memory free on Linux, counting the limit of the process's cgroup and the page cache that the system can drop, the system's warning on macOS, and below a tenth of physical memory on Windows. The kernel touches about 1.6 % of them when it boots, for its record of every page: 2 GiB and a second for a guest of 128 GiB. |
| `Monitor` | Optional. A `*Monitor` (its zero value is ready) through which `MemoryStats(ctx)` asks the running guest's kernel how it uses its memory: total, free and available memory, the page cache, page faults, OOM kills and allocation stalls, as its balloon driver reports them. It answers in a few milliseconds, and serves the next guest once this one ended. |
| `CPUs` | Number of virtual CPUs, from 1 to 16. Zero selects one. Each CPU runs on a host thread. See [limitations](#limitations) for memory ordering and cases where CPUs take turns. |
| `Accelerator` | What runs programs of the host's architecture. The default (`nil`) is automatic: directly on the host's CPU where that is available and faster, and else translated. See [direct execution](#direct-execution). |

There are three places to hook into the boot:

- A file named `init` replaces the kernel's own `/init`. The guest is then only the initramfs with its static BusyBox.
- Without a distribution disk, the kernel's `/init` starts BusyBox init. Replace `etc/inittab` to run your script once `/dev`, `/proc` and `/sys` are mounted.
- With a Debian disk, the kernel's `/init` mounts it and runs `kw/layer/usr/local/sbin/kw-init` as PID 1. Files below `kw/layer/` are overlaid on the Debian root, and the initramfs stays visible at `/run/kw-lower`.

### Direct execution

On a Mac with Apple silicon, on Linux with KVM and on [Capybara OS](https://github.com/adrianliechti/capybara) with its shadow MMU, Roomette runs Linux programs built for the host's CPU directly on it while they compute, and translates them while they mostly call Linux. Code that computes gets faster, and system calls cost a little more: see [what it is good for](accel/README.md#what-it-is-good-for). Programs for the other architecture are always translated. The WebAssembly kernel handles system calls and page faults either way.

This needs no build tag and no configuration. Where the host has nothing for it, or the guest has several CPUs or more than 4 GiB of memory, the translators run everything, and `Run` does not fail for it. macOS lets a program do it only if it is [signed with an entitlement](accel/README.md#sign-a-program-for-macos). A guest that runs this way sees the features of the host's CPU, without SVE and pointer authentication on ARM64 and without AVX-512 on AMD64. The translators offer more, also what the host's CPU lacks: use `accel.None` for programs that were built to need it.

| `Config.Accelerator` | Effect |
| --- | --- |
| `nil` | Automatic, as above |
| `auto.Open`, or one backend's `Open` | That backend. `Run` returns an error if it cannot start. |
| `accel.None` | The translators alone |

[`ROOMETTE_ACCEL`](#environment-variables) does the same from outside the program. See the [backend interface](accel/README.md) for the lifecycle, the memory and register layout, and how to add a backend.

## Examples

Run one with `go run ./examples/hello`. Each takes `-memory`, the guest's memory in MiB: `go run ./examples/hello -memory 512`.

| Example | Shows |
| --- | --- |
| [hello](examples/hello) | The smallest guest: one script that replaces `/init`. |
| [amd64](examples/amd64) | A static x86-64 Linux executable with arguments, on either host. |
| [network](examples/network) | A host service that the guest calls, and a guest port published on the host. |
| [sockets](examples/sockets) | The same two directions over `AF_VSOCK` sockets, with no network in the guest. |
| [share](examples/share) | A directory of the host, mounted in the guest. |
| [debian](examples/debian) | Debian with a persistent disk, running a command with the host's proxy servers and certificate authorities. |
| [bench](examples/bench) | Fixed CPU, process switch, memory and disk workloads, timed. |
| [browser](examples/browser) | The base shell in a web page, on the [SDK for web pages](#in-a-web-page): the browser's WebAssembly engine runs the kernel and the guest's code (Chrome or Edge, for JSPI). `/data` is a disk in the browser's private file system that is there again when the page is, and an image that the user chooses is a second disk. A web server that the guest runs opens in a frame or a window of the browser, at `/port/8080/`. |

## In a web page

Package [`browser`](browser) is an SDK in JavaScript that boots a guest in a page of the browser, where the browser's WebAssembly engine takes the place of Roomette's compiler ([its README](browser/README.md)):

```js
import { boot } from "./roomette/roomette.js";

const vm = await boot({ disks: [{ opfs: "data", format: "data" }] });
vm.addEventListener("output", (e) => terminal.write(e.data));
terminal.onData((text) => vm.write(text));
```

A guest there has a console, disks and sockets to the page. Its disks are files of the browser's private file system (OPFS), which take the space of what is on them and not of their size, or images in a `Blob` or in memory. Its TCP ports are streams of the page (`vm.connect(8080)`), and with the SDK's service worker addresses that a frame or a window opens. It has one CPU, at most 3968 MiB of memory and no network. `go run ./examples/browser -dist DIR` writes the example's page and the SDK, with the kernel and the guest CPU that it loads, for any server of static files.

## Built on Roomette

- [timmy](https://github.com/adrianliechti/timmy) builds and runs Linux containers on macOS, Windows and Linux from a single executable, with BuildKit, `crun` and Compose files. `linux/arm64` and `linux/amd64` images run on Roomette's two guest CPUs.
- [mola](https://github.com/adrianliechti/mola) opens Debian's Bash on macOS, Windows and Linux from a single executable that holds the kernel and the Debian image, with the host's home directory mounted read-write.

## What runs

The bundled kernel runs little-endian Linux ELF64 programs. Linux reads the machine type when a process calls `execve` and picks the guest CPU for it, so an ARM64 shell can start an x86-64 child and both share one kernel, one set of page tables and one file system.

| Guest executable | ARM64 host | x86-64 host |
| --- | --- | --- |
| AArch64 Linux (`linux/arm64`), ARMv8.0 up to what Docker's Linux VM offers on Apple silicon, and SVE | Translated | Translated |
| x86-64 Linux (`linux/amd64`), baseline, v2 or v3 | Translated | Translated |
| x86-64-v4 (AVX-512) | Translated, with `ROOMETTE_DEBUG=x64level=v4` | Translated: where the host's processor has AVX-512, else with `ROOMETTE_DEBUG=x64level=v4` |
| AArch64 with SVE2, SME or MTE | Unsupported | Unsupported |
| 32-bit Arm, i386, RISC-V and other Linux targets | Unsupported | Unsupported |
| Mach-O, PE, or a standalone Wasm/WASI program | Unsupported | Unsupported |

Run `file ./app` on the host to see a program's format and target. A static ELF can go straight into `Config.InitFiles`. A dynamically linked one also needs its loader and shared libraries in the guest file system. A script runs through the interpreter named on its `#!` line.

**AArch64 guests** see the features that Docker's Linux VM reports on Apple silicon, in `/proc/cpuinfo` and `AT_HWCAP` alike: AES, PMULL, SHA1, SHA2, SHA3, SHA512, CRC32, LSE and LSE2, RDM, DotProd, FP16 and FHM, BF16, FCMA, JSCVT, FRINT32/64, LRCPC and LRCPC2, FlagM and FlagM2, DPB and DPB2, DIT, SB, pointer authentication and AFP. Pointer authentication uses an implementation-defined algorithm whose PAC is zero: a signed pointer looks unsigned, and a failed authentication leaves a pointer that faults where Apple's processors trap. As Linux on arm64 has it (TBI0), a branch, a load and a store ignore the top byte of an address whose bit 55 is clear: OCaml 5 returns through return addresses that it marks with bit 60. Translated code looks for no tag; an address with one misses its tables, and the engine or the interpreter reaches the address without it, so code that tags nothing pays nothing, and a load or a store through a tagged pointer runs on the interpreter. A fault there is at the address without the tag, and system calls take no tagged pointers (no `PR_SET_TAGGED_ADDR_CTRL`).

They see SVE too, with vectors of 128 bits (`sve`, and `svebf16` with BF16): signal frames with an SVE record, `PR_SVE_SET_VL` and `PR_SVE_GET_VL`, and `NT_ARM_SVE` for `ptrace`, as on arm64. Every translator runs SVE with the host's 128-bit vectors (AdvSIMD on ARM64 hosts, which Apple's processors need, SSE or AVX on x86-64 hosts, SIMD128 in a browser) and predicates as masks of bytes, so a program built for SVE runs about as fast as its AdvSIMD build. glibc picks its SVE `memcpy`, `memmove` and `memset` then, which are as fast as the others. Gathers and scatters, the loads and stores of 2 to 4 vectors, half precision and a few rarer instructions run on the interpreter.

**x86-64 guests** see x86-64-v3: v2 (CX16, LAHF/SAHF, POPCNT, SSE3, SSSE3, SSE4.1, SSE4.2) plus AVX, AVX2, FMA, F16C, BMI1, BMI2, LZCNT, MOVBE and XSAVE with 256-bit state. On an x86-64 host whose processor has AVX-512 they see x86-64-v4 as well: AVX-512 F, DQ, CD, BW and VL, with ZMM0-31 and the opmask registers in XSAVE, signal frames and `ptrace`, and `avx512f`, `avx512dq`, `avx512cd`, `avx512bw` and `avx512vl` in `/proc/cpuinfo`. `ROOMETTE_DEBUG=x64level` sets the level instead: `v4` offers x86-64-v4 on any host, and `v3` offers x86-64-v3 on any host, so that guests see the same features everywhere. AArch64 guests see the same features on every host.

x86-64-v4 is offered only there because only there it costs nothing. Translated code then runs a guest's AVX-512 as the guest wrote it, and glibc's EVEX string functions, which glibc picks for every program once it sees AVX512VL and AVX512BW, compare with its AVX2 ones as they do on the processor itself: its EVEX `memcpy` takes 5 % longer there, its `strlen` and `memchr` 2 % and 6 % less. On a host without AVX-512, translated code would compute the opmasks with AVX2, and those functions would take up to a sixth longer than the AVX2 ones that a v3 guest gets, for programs that gain nothing from v4. `ROOMETTE_DEBUG=x64level=v4` offers it there all the same, for programs built for v4: every translator runs AVX-512, with AVX2 on x86-64 hosts without it, with AdvSIMD on ARM64 hosts and with WebAssembly's 128-bit SIMD in a browser. A program built for v4 runs faster or slower as it does natively: its `dot` takes 266 ms on the Xeon itself, against 160 ms for v3's. Small C programs built for v3 and for v4, on the engine alone, in milliseconds on a 4-core Intel Xeon (Emerald Rapids), the best of 13 runs; the last two columns are what a host without AVX-512 would pay, measured with the Xeon's left unused (`memcpy`, `strlen` and `memchr` are glibc's):

| Workload | v3 program, v3 guest | v3 program, v4 guest | v4 program, v4 guest | v3 program, v4 guest, no AVX-512 on the host | v4 program, v4 guest, no AVX-512 on the host |
| --- | --: | --: | --: | --: | --: |
| `dot` | 171 | 170 | 273 | 171 | 173 |
| `saxpy` | 98 | 98 | 60 | 101 | 64 |
| `isum` | 152 | 151 | 65 | 170 | 148 |
| `histogram` | 172 | 162 | 162 | 158 | 158 |
| `matmul` | 20 | 20 | 17 | 21 | 18 |
| `memcpy` | 201 | 210 | 220 | 216 | 288 |
| `strlen` | 74 | 73 | 74 | 86 | 87 |
| `memchr` | 72 | 71 | 69 | 75 | 77 |
| `memchr` | 72 | 74 | 76 | 70 | 73 |

Containers run as on Linux elsewhere. The kernel has namespaces, overlayfs, seccomp's filters, Landlock, bridges and veth pairs, nf_tables with the layer that `iptables-nft` speaks through, keyrings, and cgroup2 with the controllers for memory, CPU and processes, and with several CPUs for cpusets, with which container runtimes and the kubelet set their limits: a container that outgrows `memory.max` meets the OOM killer, and one with `cpu.max` gets its share of a CPU and no more. kubeadm's checks pass, with a warning for the io and hugetlb controllers, which the kernel does not have.

## Networking

`NewNetwork` gives the guest a user-mode network with DHCP, DNS and outbound access through the host, over IPv4 and IPv6. The guest is `192.168.127.2` (`GuestIP`) and `fd4f:8024:e668::2` (`GuestIPv6`), and the host side is the gateway `192.168.127.1` (`GatewayIP`) and `fd4f:8024:e668::1` (`GatewayIPv6`). The IPv6 network is a unique local one (RFC 4193) of its own. A network can have more guests, which reach each other and not the host's ports: see [Several guests on one network](#several-guests-on-one-network). A guest can also share the host's `localhost`: see [Shared localhost](#shared-localhost).

The guest's addresses, its routes and its name server are on the kernel's command line, and the boot layer's `/usr/lib/kw/rc` sets them in a few milliseconds: there is no DHCP at a start. IPv4's are in the kernel's own form (`ip=ADDRESS::GATEWAY:NETMASK:HOSTNAME:DEVICE:off:DNS`), IPv6's in that of dracut and systemd's network generator (`ip=[ADDRESS]::[GATEWAY]:64:HOSTNAME:DEVICE:off`). A guest with an init of its own sets them itself, or asks for IPv4's: the network answers DHCP with the same address. It sends no IPv6 router advertisements. The gateway answers DNS at both of its addresses; the guest's `/etc/resolv.conf` names the IPv4 one.

- `Listen(port)` opens a TCP listener on the gateway that only the network's guests can reach, and `ListenPacket(port)` a UDP socket (`net.PacketConn`), whose `WriteTo` reaches the guest's programs too.
- `ListenAt("192.0.2.1", 80)` and `ListenPacketAt("192.0.2.1", 53)` open one at any address outside the guest's subnet, which the guest reaches through the gateway, or at `GatewayIPv6`. Several addresses can serve the same port.
- `Publish("tcp", "127.0.0.1:8080", 80)` forwards a host TCP or UDP address to a guest port.
- `Dial(ctx, 80)` connects to a guest's TCP port from this process, without opening a host port, and `DialUDP(53)` to a UDP port.
- The guest reaches the host's loopback at `192.168.127.254` (`HostIP`) and `fd4f:8024:e668::fe` (`HostIPv6`). Anything listening on the host's loopback is therefore reachable from the guest: a TCP connection to either address reaches a service on `127.0.0.1` or on `::1`, whichever takes it, so it works on a host without IPv6 too. UDP goes to the loopback of the same family. The addresses have no name in the gateway's DNS: an embedder that wants one puts it in the guest's hosts file, as Docker's `--add-host host.docker.internal:host-gateway` does.
- The guest's connections and datagrams to other addresses are the host's, over IPv4 or IPv6 as the guest chose; a host without IPv6 refuses those at once, datagrams too. A port of the gateway that nothing listens on is refused, as by a host, and the guest's network is its own: no address in it is passed to the host's network. Link-local, loopback, multicast and broadcast addresses and the addresses of a cloud's metadata service are not the guest's to reach either: a connection or a datagram to one is refused, and one to a group dropped. A ping over IPv4 to an address outside the guest's network is the host's, with a socket that needs no privileges: on Windows, and on a Linux host whose `net.ipv4.ping_group_range` leaves this process out, it goes unanswered. Pings over IPv6 reach the gateway's and the host's addresses only.

The network is a TCP/IP stack in this process, gVisor's, on one link with the guest's Ethernet device: a packet goes from the guest's memory into the stack and back with nothing between. The device is standard virtio-net. Neither side verifies checksums, which a packet that never leaves the process's memory does not need, and neither computes those of TCP's large segments, which are as long as the window allows in both directions instead of the MTU. The gateway computes the checksums of the other packets that it sends: the guest's kernel takes no UDP datagram over IPv6 without one. The services on the link are Roomette's own: the gateway's DNS answers for the names of the network's guests and asks the host's resolver for the rest, so the guest resolves names as the host's programs do, with the host's hosts file, its VPN's servers and its rules for which server answers which domain; DHCP has a lease for each guest; and the forwarding makes the guest's connections, datagrams and pings the host's. On a 4-core x86-64 host a guest with one CPU downloads at about 1.2 GiB/s and uploads at about 550 MiB/s, from and to a server on the host's loopback as well as a listener on the gateway, over IPv4 and IPv6 alike. A guest with several CPUs has a pair of queues for each (multiqueue): each CPU sends on its own, and a goroutine for each pair takes what it sent into the stack, so that its CPUs send at once. On an Apple M4, four uploads at once from a guest with four CPUs move about 11 GiB/s instead of 10. Every packet for the guest comes on the first receive queue: spread over the pairs by their flows, four downloads at once were a third slower, as each queue's packets were interrupted for, copied and taken by the driver apart.

### Outbound access

`NewNetwork(ctx)` uses `NetworkDefault`, with the host access described above. To limit what guests can reach, choose a policy when creating the network.

```go
network, err := roomette.NewNetworkWithPolicy(ctx, roomette.NetworkIsolated)
if err != nil {
    return err
}
defer network.Close()
return roomette.Run(ctx, roomette.Config{Kernel: roomette.Bundle, Network: network})
```

- `NetworkIsolated` disables forwarding through the host and all host DNS lookups. The gateway still provides DHCP and answers DNS for guests on this network.
- `NetworkPublicOnly` checks the destination IP of each outgoing TCP connection, UDP flow and IPv4 ping. It excludes private and special-use ranges and the host's own addresses as of network creation. The gateway still uses the host's resolver, filters its A and AAAA answers, and skips reverse lookups for excluded addresses. Public addresses routed internally, for example over a VPN, can still be reached. Use `NetworkIsolated` when guests must stay on the virtual network.

Both policies apply to every guest added by `Join`. Guests can reach each other and services you provide with `Listen` and `ListenPacket`. The host can still use `Publish`, `Dial` and `DialUDP`. Neither policy forwards `HostIP` or `HostIPv6` to the host's loopback, and `Run` rejects `Config.Loopback` with either.

### Shared localhost

`Config.Loopback` makes the guest's `localhost` and the host's one, in both directions, for TCP and UDP, over `127.0.0.1` and `::1`. What a program of the guest listens on is on the host's `localhost` at the same port, and what a program of the host listens on is on the guest's. It is what a container with the host's network has (`--network host`), for a guest that is a machine of its own.

```go
network, _ := roomette.NewNetwork(ctx)
roomette.Run(ctx, roomette.Config{Kernel: roomette.Bundle, Network: network, Loopback: true /* ... */})
```

- A port belongs to the side that listens on it. Where both do, each side reaches its own.
- From the guest: a connection or a datagram to `127.0.0.1` or `::1`, at a port that nothing in the guest is bound to, goes to the host's loopback, whichever of the host's two addresses takes it. A port that neither side has is refused at once, UDP too. The program sees the loopback address that it used as its peer.
- From the host: Roomette listens on the host's `127.0.0.1` and `::1` at every port that a program of the guest listens on, at the guest's loopback or at all of its addresses, and at every bound UDP port below 32768, which are the ones that a program chose. A UDP service that connects its socket to its first peer, as `nc -u -l` does, keeps the same peer across idle intervals until the guest disconnects. An idle relay for an unconnected UDP service expires after 90 seconds. A port appears and goes within a second of the program's. The guest's program sees a peer on its own loopback. A port that the host already has stays the host's.
- A network namespace of the guest's own, such as a container on Docker's bridge inside the guest, keeps a loopback of its own. A container that runs in the guest's namespace shares the host's with it.

In the guest it is `kwbox loopback`, which the boot layer's `/usr/lib/kw/rc` starts: programs of the kernel's own packet filter machine (BPF), attached to the root control group, send the guest's connections on their way, and a report over vsock tells the host which ports the guest has. It needs `Config.Network` and the bundled kernel, and uses vsock ports of Roomette's own: `Config.Sockets` may be nil.

### Several guests on one network

`Join` adds a guest to a network. The guests are on one Ethernet: they reach each other at their addresses, over anything that IP carries, and by the names that they joined with, which the gateway's DNS answers with their addresses. The host does not reach them, but through the ports that are published for one.

```go
network, _ := roomette.NewNetwork(ctx)           // the network, and its first guest
db, _ := network.Join("db")                      // 192.168.127.3, fd4f:8024:e668::3
web, _ := network.Join("web", "frontend.local")  // 192.168.127.4, fd4f:8024:e668::4
web.Publish("tcp", "127.0.0.1:8080", 80)

go roomette.Run(ctx, roomette.Config{Kernel: roomette.Bundle, Network: db /* ... */})
roomette.Run(ctx, roomette.Config{Kernel: roomette.Bundle, Network: web /* ... */}) // reaches http://db:5432
```

- Each `Network` is the network as one guest has it: `IP` and `IPv6` are that guest's addresses, and `Publish`, `Dial` and `DialUDP` reach that guest. `Listen` and `ListenAt` serve every guest of the network.
- A name that several guests joined with has the addresses of all of them. A guest's name wins over the same name on the host's network.
- `Close` takes a guest off the network: its published ports close, and its names and addresses are free for the next that joins. The `Close` of the network that `NewNetwork` returned ends it for all. A guest can run again on its `Network` after it stopped, with the same addresses.
- A network has up to 252 guests. With `NetworkDefault` every guest reaches the host's loopback at `HostIP`, and the host's network through the gateway.

Packets between two guests go from one guest's memory to the other's, with the checksums and the large TCP segments left as the sender's kernel made them.

### Proxies and certificates

A guest behind a company's proxy needs the host's proxy servers and the certificate authority that the proxy signs with when it inspects TLS.

- `Proxies(os.Environ())` gives the host's proxy servers as environment variables for the guest's programs: `http_proxy`, `https_proxy`, `ftp_proxy`, `all_proxy` and `no_proxy`, in lower and upper case. They are the environment's, or where it sets none, the proxy servers of macOS's or Windows' network settings; an automatic configuration (PAC) is not read. A proxy on the host's loopback, such as one that signs in to the company's, is reached at `HostIP`. `no_proxy` adds `localhost`, the first guest's, the gateway's and the host's addresses, and the names that a container's hosts file commonly gives the host, to the host's list.
- `HostCertificates()` gives the certificate authorities that the host trusts for TLS servers: on Linux and the BSDs the files that Go's `crypto/x509` reads, so `SSL_CERT_FILE` and `SSL_CERT_DIR` where they are set; on macOS the system's roots and the authorities in the System and login keychains that the system trusts; on Windows the `ROOT` stores of the user and the machine, with group policy's and the enterprise's, less what a `Disallowed` store holds. Expired ones are left out.
- `Config.Certificates` puts certificates into the guest's trust store. Before the distribution's init starts, the boot layer's `/usr/lib/kw/rc` leaves out those that the bundle of the distribution's image already has, which on most hosts are nearly all of them, and copies the rest where the distribution keeps those that an administrator adds, as `roomette-*.crt`, and runs `update-ca-certificates` (Debian, Ubuntu, Alpine, openSUSE) or `update-ca-trust` (Fedora, RHEL, Arch). A distribution without either program gets them at the end of its bundle instead, such as Alpine's `ca-certificates-bundle`, between two lines of their own: what else the bundle has stays as it is. It happens only when they changed since the last start of a root whose changes the data disk keeps, and is undone when the host gives none. Programs that bring a bundle of their own, such as Node.js, do not read the distribution's.

## Sockets

`vsock.New` gives the guest `AF_VSOCK` sockets: streams between a guest program and this process. They need no network device, no address and no configuration in the guest, and they work before the guest has a network, or without one.

```go
sockets := vsock.New()
ln, err := sockets.Listen(1024) // before the guest boots: nothing is missed

go roomette.Run(ctx, roomette.Config{Kernel: roomette.Bundle, Sockets: sockets})

conn, err := ln.Accept()              // a guest program connected to port 1024
conn, err = sockets.Dial(ctx, 5000)   // a guest program listens on port 5000
```

- `Listen(port)` opens a port of the host, which is context ID 2 for the guest. Port 0 picks a free one.
- `Dial(ctx, port)` connects to a port that a guest program listens on. It waits for the guest's kernel to find the device, and fails at once if nothing listens. A guest that starts a service later tells the host by connecting to it first.
- A stream is a `net.Conn` with deadlines, `CloseRead` and `CloseWrite`. A stream ends with the guest; the listeners stay for the next guest.
- `ListenSeqpacket(port)` and `DialSeqpacket(ctx, port)` are the same for the guest's `SOCK_SEQPACKET` sockets, which keep the bounds of messages: each `Write` is one message that the guest's program reads with one `recv`, and each `Read` takes one message, dropping what does not fit in its buffer. A message larger than the guest's socket has room for, 256 KiB unless its program asks for more, fails with `EMSGSIZE`. A port is either a stream's or a sequenced one's.

The device is standard virtio-vsock, which the kernel's own driver serves, so any program that speaks `AF_VSOCK` works: `socat`, `ncat --vsock`, systemd socket units and OpenSSH. For the programs that do not, `kwbox` in the initramfs opens the sockets:

| Command | Does |
| --- | --- |
| `kwbox vsock open [-s] FD[,FD...]=PORT... -- PROGRAM [ARG...]` | Connects file descriptors to ports of the host, then runs the program: `kwbox vsock open 0,1=1024 2=1025 -- sh` is a shell whose input and output are one stream and whose errors are another. |
| `kwbox vsock listen [-d] [-s] PORT -- PROGRAM [ARG...]` | Runs the program for each stream that the host opens to the port, with the stream as its input and output. |

With `-d` the command returns once the port listens and serves in the background. With `-s` the sockets are `SOCK_SEQPACKET`: each write of the program is one message, and each read takes one.

A stream moves about 1.8 GiB/s from the guest to the host and 1.5 to 2.3 GiB/s the other way, measured on a 4-core x86-64 host, with no address, no DHCP and no TCP in the way.

## Shared directories

A share is a file system of the host that the guest mounts. `virtiofs.NewDir` makes one of a directory:

```go
home, err := virtiofs.NewDir("/home/me")
home.Owner = virtiofs.Owner{UID: 1000, GID: 1000}

err = roomette.Run(ctx, roomette.Config{
	Kernel: roomette.Bundle,
	Shares: []roomette.Share{{Tag: "home", FS: home, Timeout: time.Second}},
})
```

```sh
mount -t virtiofs home /mnt
```

The guest's programs and the host's then work on the same files. The device is standard virtio-fs, and the guest's kernel treats the share as it treats any FUSE file system: with its page cache, `mmap`, programs that run from it, and its own permission checks against the modes and owners that the host reports.

`Timeout` is how long the guest's kernel trusts what the host said about a file. With 0, the default, it asks whenever a program names the file and keeps nothing of a file that no program has open: the guest sees a change by the host at once, and reads a file from the host again each time it is opened. With a second, which is what such shares of other virtual machines commonly have, it keeps what it read until the file's time or size change, and what it read of a directory until the directory's time changes, and work on many files is several times faster: removing 2000 files six directories down took 0.08 s instead of 1 s, and listing a directory of 1000 files again takes 0.08 ms instead of 0.9 ms.

A `Dir` serves the directory with the rights of the process, and nothing outside it: it opens files through `os.Root`, so no link leads out, and the guest's kernel resolves links itself, inside the guest. What the host's file system cannot hold of a guest's files, the `Dir` keeps in memory for as long as it is in use:

- The owner. Files belong to `Owner`, except those that a guest program created as another user or gave away with `chown`. On Windows NTFS keeps it, as below.
- On Windows, the mode on a file system without extended attributes, such as FAT or exFAT.
- FIFOs, sockets and device nodes that guest programs create. The host has an empty file for each, which `Close` removes, and the guest's kernel does the rest, as it does for those on a disk: they connect the guest's programs, not the guest and the host.

On Linux and macOS a `Dir` holds open the directories that the guest looks into, up to 1024 of them, and reaches a file from the nearest one: a request at any depth costs the host one lookup, not one for each directory on the way through `os.Root`. Six directories down, `stat` of 2000 files took 0.74 s instead of 1.15 s, and 0.29 s instead of 0.61 with a `Timeout` of a second. A directory that the guest knows stays the one it knows wherever the host moves it meanwhile, as an open file does. On Windows a `Dir` reaches every file from the top.

On Windows, NTFS keeps the owners and modes that the guest gives files, in the extended attributes that WSL keeps them in: `$LXUID`, `$LXGID` and `$LXMOD`. They outlast the `Dir`, WSL shows them on a drive mounted with `metadata`, and what WSL set there the guest sees. They take no administrator: writing them takes the right to write the file's extended attributes, which the right to write the file includes. A file that has none has the modes that a umask of 022 leaves, 644 and for a directory 755, and belongs to `Owner`; one that Windows has as read-only has no write bits. So a program that the host put in the share runs in the guest once the guest has made it executable with `chmod +x`, and stays executable. A program that replaces a file, as many editors do when they save, and `git checkout` leave a new file without the attributes. A `stat` reads them from the open of the file that it takes anyway, which adds about a sixth to its time: 95 µs instead of 82 for a file three directories down on a hosted runner. Writing them opens the file with the right to write its extended attributes and no more, so another program that has the file open does not stand in the way.

A link that the guest makes to a path with a drive or a share, such as `C:/Users/me/src`, or one that a program built on the share translates from another share, is one that Windows programs follow too: the `Dir` writes the target as the NT path that Windows follows (`\??\C:\Users\me\src`), and a link to a directory as a directory link, which Windows lists. The guest reads the target back as it gave it. A target without a drive, such as `/etc/passwd`, leads nowhere on the host. On every host a link has the mode 777, as on Linux.

Extended attributes are the host's on Linux and macOS (`virtiofs.XattrFS`): `user.*` attributes are the host file's own (on macOS, which has no namespaces, `com.apple.quarantine` is the guest's `user.com.apple.quarantine`), so `cp -a`, `rsync -X` and `tar --xattrs` keep them. The guest's `security.*` and `trusted.*` attributes, such as the capabilities that `setcap` gives a program, are user attributes of the host under `user.roomette.` (on macOS `roomette.`), which the host keeps without privileges and the guest cannot set as `user.*` attributes. A write, a truncation or a `chown` by a program without `CAP_FSETID` takes set-user-ID, set-group-ID and capabilities from the file, as Linux does, and the share does it without the guest's kernel asking for the file's capabilities at every write. POSIX ACLs are not kept, and Windows hosts have no attributes for the guest.

The guest's `copy_file_range` is the host's: `cp` in the guest copies within the share without the data passing through the guest, and on Linux the host's file system clones the blocks where it can (Btrfs, XFS). `fallocate` allocates, and on Linux punches holes, and `lseek` finds a sparse file's data and holes, on Linux and macOS. `sync` in the guest syncs the host's file system (on Linux `syncfs`, on macOS `sync`). `statx` says when a file was made where the host's file system keeps it. On Linux hosts a program can make a file without a name (`O_TMPFILE`) and give it one with `linkat`, as installers and editors do to put a finished file in place; elsewhere it gets `EOPNOTSUPP` and makes a named file, as on a file system that has none.

`virtiofs.ReadOnlyFS(home)` is the same files for a guest that is not to change them, and one `Dir` can serve several shares, of one guest or of several at once. `Owners` and `SetOwner` carry the owners that a `Dir` keeps from one to the next.

The guest's kernel opens and closes the files of a share that is only read (`ReadOnlyFS`, `FromFS`) by itself, and the host reads what it names: opening, reading and closing a small file that the guest has cached takes 1.4 µs instead of 14. A program may open such a file to write; its writes fail with `EROFS`, as does an open that truncates.

`virtiofs.FromFS` makes a share of any `fs.FS`, for a guest that only reads: files that the program embeds, a zip archive, files in memory, or a directory.

```go
//go:embed assets
var assets embed.FS

Shares: []roomette.Share{{Tag: "assets", FS: virtiofs.FromFS(assets), Timeout: time.Hour}}
```

The files belong to the guest's root and have the modes that the `fs.FS` reports. A file that cannot be read at an offset, such as a compressed file in an archive, is read into memory whole when the guest first reads it.

Anything else that can answer for files by their paths is a share too: implement `virtiofs.FS`, or embed a `Dir` and change what it answers.

A request is served on the guest CPU that makes it, in the guest's memory: a read fills the guest's pages straight from the host's file. A large file that the host has in memory reads and writes at about 1.2 GiB/s, and a request for a file's attributes takes about 20 µs, of which the host has 2. File locks hold among the guest's programs only.

## Disks

A read-only image can stay compressed on the host. Package [`zdisk`](zdisk) gives the guest the image's bytes and decompresses the parts that it reads, so the guest's kernel needs no compression of its own, and what is compressed takes none of the guest's memory:

```go
image, err := zdisk.Open(file, size) // an io.ReaderAt and the size of the compressed image
disk := roomette.Disk{Image: image, Size: image.Size()}
```

`go run github.com/adrianliechti/roomette/cmd/zdisk IMAGE COMPRESSED` compresses an image, as `zdisk.Compress` does. The result is a Zstandard stream in the [seekable format](https://github.com/facebook/zstd/blob/dev/contrib/seekable_format/zstd_seekable_compression_format.md), frames of 256 KiB that decompress on their own and a table of them, so `zstd -d` gives the image back. Larger frames (`-frame`) make it smaller, and reads that are far apart slower.

The Debian example uses the `debian.erofs.zst` image that [mola](https://github.com/adrianliechti/mola) builds ([examples/debian/main.go](examples/debian/main.go)): an erofs image without compression of its own, compressed this way. It downloads the image from mola's main branch on first use and attaches it as the first disk.

The kernel bundle carries a template for a persistent ext4 data disk. `DataDiskTemplate(kernel)` extracts it, and `Seed` makes a file that disk: a sparse file of 4 GiB, or as long as the file was if that is longer, which on Windows `Seed` marks sparse. With that disk attached, changes to the Debian root survive a reboot. Only one guest may use a data disk at a time. A guest that is killed loses what its programs wrote in about the last second and did not `fsync`, as a computer does whose power fails.

An overlay is a writable disk over a read-only image: it reads as the image until the guest writes, and what the guest writes goes to a file of its own, the delta. Guests that start from the same disk each get an overlay of one image, which none of them changes, instead of a copy of it:

```go
image, err := os.Open("root.img") // or a zdisk.Image
delta, err := os.Create("changes")
base := roomette.OverlayBase{Image: image, Size: imageSize, ID: digest}
overlay, err := roomette.NewOverlay(delta, base, 64<<30) // a disk of 64 GiB
disk := roomette.Disk{Overlay: overlay}
```

`OpenOverlay(delta, base)` opens a delta again, with what the guests wrote to it, over the image it was made over: it compares the image's size, the ID and a checksum of 16 of its blocks with those it was made with, and returns `ErrOverlayBase` for another image. A disk that is larger than its image reads as zeros past the image's end, and a file system there can grow into it.

The delta is a sparse file: a header, a map with a bit for each block of 4 KiB, and the blocks that the guest wrote, each where it is on the disk. It takes space only for those blocks, a block that the guest writes again is written in place, and a discard frees the block and marks it, so that it reads as zeros and not as the image. There is no table of where blocks are, as in qcow2: the host's file system keeps it, as it does for a data disk. The first write of part of a block also reads the rest of the block from the image. Requests for different blocks are served at the same time, from every queue. The map takes 32 KiB of memory for each GiB of the disk, and a flush writes the blocks first and then the parts of the map that changed, so that with `SyncFull` and `SyncOrdered` each block reads after a power failure as the guest last flushed it or as it wrote it since. `Run` flushes an overlay when the guest stops; what the guest wrote since its last flush is lost if the process is killed while the guest runs. Only one guest may use a delta at a time, and the image must not change.

In the disk workloads of the bench example, `go run ./examples/bench -overlay disk` beside `go run ./examples/bench disk`, overlays of the two files took as long as the files themselves, within the noise of a shared host, except for flushes that change the map: writing and flushing 200 small ext4 files one at a time took 0.31 s instead of 0.24 s.

`Disk.Sync` selects what a guest flush, such as `fsync`, does to the backing file. Data the guest wrote to a file survives the guest and the process in every mode.

| Mode | After a power failure or host crash |
| --- | --- |
| `SyncFull`, the default | Flushed data is on the drive. |
| `SyncOrdered` | The file system is consistent, but the last flushed data may be missing. |
| `SyncNone` | The file system may be corrupt. |

`SyncOrdered` only differs on macOS, where a full flush makes the drive empty its cache and is much slower. Other hosts treat it as `SyncFull`.

A writable disk takes discards (TRIM) and write-zeroes. The space the guest frees goes back to the host where the host's file system can free part of a file: ext4, XFS, Btrfs and APFS can, and on Windows NTFS and ReFS can for a sparse file, as `Seed` makes a data disk. The kernel's `/init` mounts the data disk with `discard`, so the blocks of a deleted file are freed at once, and `fstrim` frees what was deleted before. A data disk can therefore be far larger than what it holds.

A disk is a standard virtio-blk device with a queue for each guest CPU. Each disk has a thread of its own for reads and writes of more than 64 KiB and for discards, and the guest goes on while it works: read-ahead and write-back overlap with the guest's code. A smaller read or write, or a flush, which the guest usually waits on, is served at once on the guest CPU that asks for it; with several CPUs, each sends its own requests. A request reaches the host's file in one call where the host has vectored I/O (Linux and macOS), and on Windows in one positioned `ReadFile` or `WriteFile` a segment, without the lock and seeks of `os.File.ReadAt`. A flush writes the data and what it takes to find it again, but not the file's times: `fdatasync` on Linux, `NtFlushBuffersFileEx` on Windows where the file system takes it.

## How it works

| Layer | What Roomette does |
| --- | --- |
| Kernel execution | [`internal/kernel`](internal/kernel) compiles the kernel's WebAssembly to native code, provides linear memory, switches kernel stacks and implements the host calls for clocks, the boot console and the devices. |
| Virtio devices | Every device is a standard virtio device, which the kernel's stock drivers serve: the console (virtio-console), disks (virtio-blk), the network (virtio-net), sockets (virtio-vsock), shares (virtio-fs), random numbers for `/dev/hwrng` and the kernel's entropy (virtio-rng), and the balloon through which the guest gives back the memory that it frees (free page reporting), the host takes memory that it uses when the host's own runs short (inflation), as much as the guest's kernel says it has available, and the guest reports how it uses its memory (statistics; virtio-balloon). They are virtio-mmio devices, whose registers the kernel reads and writes through two host calls, and [`internal/virtio`](internal/virtio) is the host's side: the registers, and the queues, which are rings in the guest's memory that the devices read and fill in place. Every guest CPU calls the host for a device, and is interrupted for what the device did for it; the queues have event indexes (`VIRTIO_F_EVENT_IDX`), with which a driver calls only when the device has taken what was there, and the device interrupts only where the driver asks it to: 500 TCP connections of a guest with four CPUs take a third of the time they took without; what a device does by itself, such as taking a packet for the guest, it brings to the CPU that it last heard from. The network's stack is gVisor's, and its DNS, DHCP and forwarding are Roomette's. |
| Guest CPUs | [`internal/a64`](internal/a64) and [`internal/x64`](internal/x64) translate ARM64 and x86-64 application code. Each has a Go interpreter for instructions the translator hands back. Both use [`internal/mmu`](internal/mmu) to walk Linux's page tables. An [accelerator](accel) executes applications of the host architecture directly where the host has one. In a browser, the `wasm` subpackages translate to WebAssembly for [`internal/wasm`](internal/wasm). |
| User MMU | Roomette walks each address space's four-level page tables, checks user permissions, caches translations and reports faults. Linux owns the tables, maps pages, does copy-on-write and handles the faults. |
| Linux and boot | [`tools/kernel`](tools/kernel) holds the `arch/wasm` port and other Linux patches, the CPU ABI and adapter, the initramfs, the disk template and the bundle writer. Upstream Linux supplies system calls, processes, signals, scheduling, file systems and TCP/IP. |

### Where the code is

```
roomette            Run and its configuration; the disks (blk.go, overlay.go), the network (net.go, with dns.go, dhcp.go and forward.go), the balloon, entropy (rng.go)
accel/              direct execution: the interface, its backends for KVM, macOS and Capybara, and their choice (auto)
vsock/              the guest's AF_VSOCK sockets: the virtio-vsock device, listeners and streams
virtiofs/           shares: the virtio-fs device, its FUSE server, and a directory of the host
zdisk/              a disk image kept compressed on the host; cmd/zdisk compresses one
internal/
  virtio/           the virtio-mmio devices' host side: their registers and queues
  kernel/           the kernel on a native host: its module read, compiled to host code, run
  a64/  x64/        a guest CPU each: the interpreter, the translators to host code (engine*, translate_*)
    wasm/           its translator to WebAssembly
  mmu/              the guest's page tables, as both CPUs read them
  guest/            both CPUs on their interpreters alone, for a host without a translator
  host/             the host's system and processor: memory for code, address space, ARM64 features
  hostfile/         the host's files as disks: vectored I/O, holes, sparse files, flushes
  hostcerts/  hostproxy/   the certificates that the host trusts, and its proxy servers
  strace/           the system calls of a guest, printed
  settings/         the environment variables
  wasm/             the browser's side: the format, the block builder, the runtime, the JIT
browser/            the SDK for web pages: roomette.js for the page, worker.js and host/ (the devices) for its worker, sw.js for the ports
  cpu/              the guest CPU of a page: both interpreters and translators, compiled for js/wasm
tools/kernel        the kernel's sources and build
tools/cpu           the CPUs' conformance suite
```

### The kernel compiler

`Run` compiles the kernel module to host machine code when it starts, in one pass over each function and on all the host's cores, and every run gets its own kernel instance.

- WebAssembly operand-stack values stay in registers along straight-line code. The integer locals a function uses most, weighted by loop depth, get a register for the whole function: first those that calls keep, and in a function that calls, on ARM64, eight more of those that calls take, for locals used at least as often as the function calls, which it stores beside its own and loads back around each call. A function that calls nothing takes those eight first on ARM64, and the argument registers that its parameters leave free, and one that then needs no frame is entered past its prologue. `chacha_block_generic`, which `/dev/urandom` runs, keeps 19 locals in registers instead of 7, and reading `/dev/urandom` takes 37 % less time.
- A local starts as zero, as WebAssembly says, only if the function may read it before it writes it, which the pass that chooses the registers finds out: a write counts for the reads after it in its block. That leaves 12132 of the kernel's 67231 locals to set, and a function that returns early does not store to a frame that it never uses. On the x86-64 hosts of the benchmarks a page fault takes 2 % to 9 % less time for it, and a pipe and a file of tmpfs 2 % to 5 %.
- `memory.copy` and `memory.fill`, which the kernel's `memcpy`, `memset` and `clear_page` become, are routines of the compiler: `rep movsb` and `rep stosb` on x86-64, and on ARM64 64 bytes at a time through vector registers, with `DC ZVA` for the zeros of 256 bytes or more where the processor clears blocks of 64 bytes with it. A copy of half a page or more goes backward there if its source ends where the source of the last one began: the pages of a file often follow one another downward in the memory, a Neoverse fetches ahead of a copy across the pages only in the direction that the copy goes, and against it a page from outside the cache takes twice as long (`BenchmarkBulk` in `internal/kernel`). With these and the locals, on a Neoverse-V3: a read of `/dev/zero` takes 56 % less time, a read from tmpfs 32 %, a pipe 22 %, a read of a disk through the page cache 14 % to 19 %, a page fault 14 % and a write to tmpfs 12 %.
- Guest memory (`Config.Memory`, 3 GiB unless set) is at the start of a larger address-space reservation, and loads and stores are unchecked: no address compiled code can form leaves the reservation. The kernel's addresses are 64 bits wide. Up to 4 GiB of memory, an access uses the low 32 bits of its address and the reservation is 8 GiB, as for a kernel with 32-bit addresses. Above that, an access masks its address to the next power of two, and the reservation is that much and 4 GiB more, for the constant an access adds. The price: above 4 GiB an out-of-bounds kernel access may read or write elsewhere in the guest's memory. One that faults makes `Run` return an error on Linux, such as `kernel: memory fault at memory address 0x1c0000000 in do_page_fault`: a handler of SIGSEGV and SIGBUS, put in front of Go's, takes the faults of the kernel's code to a stub that leaves it as a trap does, and passes any other fault on to Go. Other guests of the process go on. On macOS and Windows such a fault still crashes the process with a Go fatal error.
- Every Linux task has its own native stack, and all those of a CPU run on one goroutine: a task switch is a stack switch.
- With the default software CPU on an ARM64 host, the kernel's imports that run user code (`cpu_run`, `cpu_x64_run`) call the translator's own entry, in machine code, before they ask Go: it runs the translated code from the jump cache as far as the next system call, or another event of an instruction, or the end of the time slice, and leaves anything else to Go (a block to look up or translate, a page to look up, an interrupt that is pending). A guest CPU of several takes its lock in machine code for it, a word that Go's side waits for by looking again, and leaves the run to Go while another CPU holds it or has asked it something. The import that clears the exclusive monitor before each return to user code is machine code too. A system call takes 85 ns instead of 200 for an ARM64 program and 88 ns instead of 200 for an x86-64 one, with four CPUs 87 ns instead of 230, and two programs that pass a message back and forth through a pipe take 27 % and 16 % less time, with four CPUs 30 %.
- The translator of x86-64 guests runs a `SYSCALL` that ends a block itself, without the interpreter: a system call of an x86-64 program on an x86-64 host takes 15 % less time.
- Compiling the kernel leaves about 20 MiB of garbage on the Go heap. It goes back to the host when the guest's first program starts, instead of staying with the process until the heap has grown enough for the next collection.
- The bundled kernel is built for several CPUs (`CONFIG_SMP`). Each CPU is another instance of the compiled module on a goroutine of its own: the instances share the code, the table and the memory, and each has its own globals and stacks. With several CPUs the kernel's atomic accesses compile to the host's locked or exclusive instructions, and with one to plain loads and stores, which is why that kernel costs a guest with one CPU nothing. `memory.atomic.wait` and `notify` are how its CPUs sleep and send each other interrupts, and compiled code runs outside the Go scheduler's view, as a system call does, so that a garbage collection never waits for a CPU that spins for another one. To wake a CPU that sleeps takes the host tens of microseconds, so the kernel does not wake one for what the CPU at hand does as well: a new process begins on its parent's CPU and moves to an idle one only if the parent is still running 200 µs later (a patch to the scheduler, in [`tools/kernel`](tools/kernel/patches/linux)). A CPU that is about to sleep looks for its wakeup first, as KVM polls before it halts a guest's CPU, for as long as that has paid in its last waits, from nothing to 200 µs: while no more CPUs are awake than the host runs goroutines at once (`GOMAXPROCS`), counting those of every guest in the process, so that looking takes a processor from nobody. Two programs on two CPUs that pass data through a pipe wait for each other that way without sleeping, which takes about a quarter off the time of such a pipe. On Linux a CPU then sleeps in a futex of its own, as long as the guests' CPUs together are no more than `GOMAXPROCS`: a notification wakes the very thread that sleeps, where a goroutine that sleeps on a channel waits for the Go scheduler to find it a thread, and for that thread to wake. With four CPUs on a host with four cores, a message through a pipe between programs on two of them takes 11 µs instead of 25 µs, the median, and 52 µs instead of 111 µs at the 99th percentile. With more CPUs than that, a thread that a futex woke would wait for a turn of the host's processors besides, which a goroutine gets from the scheduler as it wakes, and the CPUs sleep on channels, as they do on other systems. A guest with one CPU sleeps in a futex on Linux too, which its devices wake: on a Go timer it woke up to a millisecond late, as the Go runtime of a process with nothing else to do waits in `epoll_wait`, whose timeout is in milliseconds, and a program's sleep of 100 µs took 1.17 ms instead of 0.17 ms.
- The kernel's `crc32c`, which ext4 uses for all its metadata, runs on the host's CRC instructions for 128 bytes or more; the kernel computes a shorter one itself, from tables, eight bytes at a time.

The compiler covers what the kernel uses and a little more: one memory, one table, tail calls, and the fixed-width SIMD instructions that a kernel built with `-msimd128` has (NEON on ARM64, SSE4.2 on x86-64), but no integer–float conversions and at most one result. Anything else is an error when `Run` starts. Hosts other than ARM64 and x86-64 have no compiler, and `Run` returns an error there.

### Translating guest code

Linux hands the user register frame, page tables and an instruction budget to the host through `cpu_run` (AArch64) or `cpu_x64_run` (x86-64). Both guest architectures share one design:

- Translation is per physical page and independent of the virtual address, so every process that maps a library runs the same translation.
- A load or store looks its guest page up in a table. Accesses within one block through one base register, such as a stack frame or one structure's fields, share a single lookup, as long as the block changes the register by nothing but constants. Translated x86-64 code on x86-64 hosts goes further: it follows what a block copies between registers too, so that accesses share one through different registers, as do pushes, pops, calls and returns, and what they have in common is checked once for all of them where the first one is. If their bytes turn out to be in two pages, the block goes on in a copy that looks each one up, which is made only then: hardly any block needs it, and the code is a third smaller than with a copy for each. An access that reaches into a second page leaves translated code, and the engine makes it from Go if it is a plain load, store or move, such as the unaligned vector loads of `memcpy`, and the interpreter otherwise.
- Each CPU's translators keep their tables of the seven address spaces that ran there before the one that runs: the pages that they found to load from, where they found code, and their cache of block entry points. The kernel has a log of the last 64 changes to each address space's mappings, and on a switch has them flush the ones that they missed and take the rest back, unless there were more: two programs that take turns, such as the two ends of a pipe or a database server and its clients, do not look up their pages and their code again after every turn, nor do the threads of a Go program, which maps and unmaps memory all the time, when they come to a CPU that ran something else meanwhile (`go build` of a program with `net/http` takes 7% less time on four CPUs since), and a switch copies nothing. The tables of one address space are 16 MiB for AArch64 code and 24 MiB for x86-64 code, mostly untouched: they are the host's memory outside the Go heap, which takes nothing for what is never touched, and without transparent huge pages, which would make a touched entry 2 MiB. Programs that come and go touch more and more of them, each at addresses of its own, so a CPU that has run no user code for two seconds gives them back to the host, as QEMU shrinks the TLBs of a CPU that does little: after 2000 short programs on four CPUs the process held 474 MiB, and 194 MiB once the CPUs had idled for five seconds.
- Branches within a page jump straight to their target's translation. Calls, returns and cross-page branches go through a cache of block entry points, and a block that runs into an existing one jumps there instead of translating it twice. A new process, whose cache is empty, gets the blocks of a page that something besides the page's own branches led to all at once when it first comes to the page. On an ARM64 host a return goes first where the host came back to from its call, if the last of the calls that a ring keeps returns to the same address (below). x86-64 code on an x86-64 host has a ring for that too, and for every other jump to another page a slot of the address space's own, which leads straight to the block once the jump was taken (below).
- Self-modifying and JIT-compiled code works. After the first store into a page with translated code, the guest writes freely; the next time code runs from that page, only the blocks whose bytes changed are retranslated. `ic ivau` and the kernel's own code writes trigger the same check.
- A block looks for a pending interrupt when it starts in a guest with several CPUs, whose CPUs interrupt each other; with one CPU, interrupts are raised between runs of translated code.
- With several CPUs each has translators of its own, and all run at once, on one cache of translated code for AArch64 and one for x86-64: what one CPU translated, the others run as it is. `go build -a fmt` in a guest translates 171,000 blocks of AArch64 code on one CPU, and on four 506,000 with a cache for each CPU but 171,000 with one; the same build for x86-64, 172,000 blocks on one CPU, and on four 518,000 against 172,000. Translating is a small part of what a build costs, and on a host with four cores the build takes about as long either way: on four CPUs 19.0 s with a cache for each CPU against 18.5 s with one for AArch64, and 23.7 s against 24.5 s for x86-64, the medians of five runs. A cache that the CPUs share is as large as each CPU's was: `go build -a std` on four CPUs filled 96 MiB of AArch64 code 7 or 8 times, and translated 519,000 blocks instead of 688,000, or 238,000 in the 128 MiB that are the default since; for x86-64 it translates 242,000 instead of 705,000, in the 256 MiB of an x86-64 host. Which pages a CPU found code in, where, and whether it hears of every store into them stays its own. A CPU that drops blocks of a page whose bytes changed leaves them where they are, and the others look at the page again before they run its code, or when they hear of the store. A branch goes straight to another block of its page only while no CPU's translated code stores into the page unseen, and a jump to a block whose last x86-64 instruction ends in the page after goes through the jumping CPU's cache of block entry points, which has the block only where that CPU found the page after it to be what the block was made from. A CPU holds a cache's lock while it makes a block, which takes some 15 µs, or compares a page with its blocks. Most lookups need no lock: each page has an index of the blocks that caches of entry points take, which a CPU reads as it is. One that finds the lock held looks again until it is free, without sleeping and without being given the lock: with a `sync.Mutex`, whose waiters sleep after a while and are handed the lock when they have waited for a millisecond, the CPUs waited for 10 s of their time in a C build on four CPUs (`make -j4` of Lua) instead of 6 s, more than half of it for each other to wake up, and the build took 9% longer. A full cache starts again once no CPU runs translated code. `ROOMETTE_DEBUG=sharecode=0` gives each CPU a cache of its own. Guest atomic instructions, exclusive pairs and LOCK prefixes are the host's, and so are the barriers. Each page of guest memory has a word that says which CPUs run code from it unchecked and which store into it unseen, and no CPU waits for another to change it. A store into a page whose code other CPUs run is the interpreter's, which tells them afterwards if it changed bytes that a CPU made code from: each then looks, before it starts another block, whether code of its own changed, and goes on as it was if none did. A CPU that keeps storing into such a page has its translated code store freely after a while, and the others then compare each block with the page every time before they run the block, until it stores through its translator again.
- An ARM64 processor lets one core's loads and stores pass each other as other cores see them, but for barriers and the accesses that acquire or release. An x86-64 processor keeps them in order, but for a load that passes a store before it to another place (total store order), and x86-64 code that hands data to another thread with plain stores and loads counts on that: a spin lock that a MOV releases, a sequence lock, a lock-free queue. Translated x86-64 code on several CPUs of an ARM64 host keeps that order (`ROOMETTE_DEBUG=x64order=tso`, the default). A load of a general register is LDAPR, or LDAR on a processor without ARMv8.3's LRCPC, and a store is STLR. Those need an address aligned to the access's size, or with ARMv8.4's LSE2 one within 16 aligned bytes, so an access that is not is a plain one out of line, with a barrier after a load or before a store; the processor makes that atomic within 16 aligned bytes with LSE2, and x86-64 within a cache line. A load of a vector register is followed by `DMB ISHLD` and a store of one follows `DMB ISHST`, and repeated MOVS and STOS have `DMB ISH` before and after. LOCK-prefixed instructions and XCHG are ARMv8.1's atomics that both acquire and release, which are full barriers, as Linux counts on for its own; a LOCK CMPXCHG that fails has a `DMB ISH` after it, MFENCE is one, and LFENCE and SFENCE need nothing more. The interpreter fences each instruction that touches memory, and every entry into translated code and exit from it is a full barrier. It makes the code larger than `relaxed` does: 30 % for an x86-64 busybox's `sort`, `gzip` and `sha256sum` on two CPUs, from 49.1 to 63.8 bytes an instruction (`ROOMETTE_DEBUG=stats=1`), and for the random programs of the differential tests 21 % for general registers and 12 % for AVX. What it costs in time depends on the processor; a guest with one CPU pays none of it.
- AArch64 code keeps its own order on either host. On x86-64 its loads that acquire and stores that release are the host's plain ones, which x86-64 keeps in order, but among several CPUs STLR is an XCHG and STLUR a store and a locked OR, so that a load that acquires after one waits for it, and DMB and DSB are a locked OR. On ARM64 they are the host's own, but for LDAPUR and STLUR, which have barriers. The interpreters of both architectures fence the guest's barriers among several CPUs.
- The interpreters make a load or a store of one, two, four or eight bytes one access of the host's, and store each byte of a longer one once, up to the 64 of a vector register (`mmu.Copy`). Go's `copy` makes a short one of whatever is fastest: on an x86-64 host it stores one byte twice and two bytes one at a time, and on an ARM64 host it stores two, four or eight bytes twice. A second store that comes after another CPU took the lock that the first one released releases it again, and a spin lock of XCHG and a MOV lets two threads in: of 1,600 runs of four threads on 16 CPUs with the interpreter alone, 110 had two threads inside, and none of 1,500 since. With the translators it was 6 runs of 4,300, from the stores that they leave to the interpreter.

**AArch64 on ARM64 hosts** copies most register-only instructions as written. The guest has nine more general registers than the host can spare, so x7 and x11–x18, the ones code uses least, live in memory: the host's x30 is the link register of translated calls. A guest call is a BL, and its return a RET to where the host comes back to, if the last of the 32 calls that a ring keeps returns to the same address: the processor predicts such a return from its BL, where a jump through the cache of block entry points that serves every other return it predicts from where that jump went before. Clang compiled the kernel's `kernel/sched/core.c` in 2.8 s instead of 3.4 s; a Python program whose returns were well predicted before took 2% longer. A load or a store through the stack pointer looks first at the page that the stack was last found in, and the code that leaves a block for the engine lies apart from the code that runs, in segments of its own. Flags, floating point and AdvSIMD run on the processor with the guest's FPCR; floating-point extensions up to ARMv8.7 are copied where the processor has them.

**AArch64 on x86-64 hosts** rewrites every instruction. x0–x4, x8, x19 and the stack pointer live in host registers and the flags in x86 flags. Scalar floating point runs on SSE2 while FPCR is zero, and a result the two architectures could disagree on goes to the interpreter. Conversions between halves and singles, scalar and vector (`FCVT`, `FCVTL`, `FCVTN`), run on F16C where the host has it, under the same rule; a double goes to a half on the interpreter, since through a single it would be rounded twice. AdvSIMD has translations for what C libraries, checksums and a Java virtual machine use most; SHA-256 and AES use the processor's instructions, while SHA-512, SHA-3 and CRC-32 use general registers and carry-less multiplication.

**x86-64 on x86-64 hosts** runs most instructions as the guest wrote them, re-encoded with host registers and host addresses. RAX, RCX, RDX, RBX, RBP, RSI, RDI and R10 stay in their own registers and RSP, R12 and R13 in others. XMM and YMM registers are the host's, so AVX, AVX2, FMA and F16C run natively, except gathers, masked moves and instructions the host lacks. With AVX-512 on both sides ZMM0-31 and the opmask registers are the host's too, and EVEX instructions run as the guest wrote them, except gathers, scatters, VRCP14 and VRSQRT14 where the host's approximations are not the interpreter's, and masked accesses that reach a page that is not there. Without AVX-512 on the host, the low halves of ZMM0-15 are the host's YMM registers, a 512-bit operation is two of 256 bits and an opmask a blend; what a block needs of the upper halves and of ZMM16-31 it holds in YMM registers that its instructions leave free, from block to block around a loop. Guest flags stay in host flags, saved around lookups only where something still reads them, or for faults as well with `ROOMETTE_DEBUG=x64flags=exact`. A lookup is a PEXT, a compare and an addition from memory. A jump to another page goes through its slot, and a return through the slot of the call that it belongs to, if the last call that the ring has for that place on the stack left the same return address: neither touches the cache of block entry points, nor registers that the guest's code has in use. Divisions run natively after a check that they cannot trap, and repeated MOVS and STOS within their pages run as the host's string instructions. The code that leaves a block for the engine or for a slower way, three fifths of all of it, lies apart from the code that runs, in segments of its own, but for that of the branches that are taken, which goes on with the block's: on a 4-core AMD EPYC (Zen 4), Clang compiled the kernel's `kernel/sched/core.c` in 8.5 s instead of 9.7 s, with a third fewer misses of the instruction cache.

**x86-64 on ARM64 hosts** keeps all sixteen general registers in X0–X15 and the XMM registers in V0–V15. N, Z and V map to SF, ZF and OF, and C to inverted CF, so every x86 condition is one ARM64 condition; each instruction computes only the flags something reads. SSE floating point uses FPCR's alternate handling where available (ARMv8.7, Apple M2 and later) to match x86 NaN and min/max behaviour. AVX and AVX2 become AdvSIMD on two 128-bit halves and AVX-512 on four, with opmasks as masks of bytes, FMA becomes FMADD/FMLA, and BMI and MOVBE become their ARM64 equivalents. SSE4.2 string compares, which glibc uses for `strcmp`, `strspn` and `strcspn`, are AdvSIMD code for every mode. Long 64-bit divisions run in a flag-preserving stub. A guest call is a BL or BLR, and its return a RET to where the host comes back to, if the last of the 32 calls that a ring keeps returns to the same address, as for AArch64 guests: Clang compiled `kernel/sched/core.c` in 2.6 s instead of 3.1 s on an Apple M4, and a Python program took as long as before. Processors without the ARMv8.4/8.5 flag instructions run the same translations with a few more instructions.

**In a browser** ([browser](browser)), [`internal/a64/wasm`](internal/a64/wasm) and [`internal/x64/wasm`](internal/x64/wasm) translate the architectures' blocks to WebAssembly modules that the browser compiles, with the format, the block builder and the runtime of [`internal/wasm`](internal/wasm). They use the kernel's memory directly, keep guest registers in locals, turn a compare and the branch that reads its flags into one comparison, and check FPCR once in a block, before its first instruction of floating point that needs FPCR's default, where they checked it at every such instruction: a loop of scalar additions and multiplications takes 3 % less time. A runtime module per architecture dispatches between blocks through a jump cache and fills a table of guest pages from the page tables, so the Go interpreters, compiled to WebAssembly and working on a copy of the kernel's memory, see only code that is cold, faults, and the instructions without a translation: x87, MMX and system instructions, and rare forms of the others (`WT_COVERAGE=1`, below, lists them). A ZMM register is four `v128` locals and an opmask an `i64` one. An x86-64 block goes on into the next page where an instruction or a loop reaches into it, and is dropped when that page changes or the guest maps another there. Most loads and stores that cross into the next page stay in the translation, which looks up both pages before it copies either part: AArch64 code copies the parts itself, and x86-64 code, whose operands may be 64 bytes and both read and written, has the runtime copy them into a scratch area of the register frame and back.

Faults, the cross-page accesses that the translators leave, and anything without a translation go back to the interpreter at the original instruction, with registers and flags exactly as the guest's processor would have left them, but for x86-64 flags that nothing reads any more (the setting `x64flags`). The interpreters raise SSE exceptions as an AMD EPYC does, masked or not, and implement every x86-64-v3 and x86-64-v4 instruction.

### Correctness

Both CPUs are checked against real hardware:

- `go test -run TestCPUConformance -v .` compares both execution modes with records from native ARM64 and x86-64 Linux. `python3 tools/cpu/generate.py` reports dedicated forms and missing mnemonic families. [Conformance suite](tools/cpu)
- The VEX decoder was checked against GNU objdump, LLVM and an AMD EPYC. AVX, FMA and F16C floating point agree with the EPYC in results, MXCSR flags and signals, including special values, every rounding mode, DAZ and FTZ.
- The EVEX decoder was checked against GNU objdump, LLVM and an Intel Xeon (Emerald Rapids) on 258,960 encodings: which of them fault, and what the others are. Random AVX-512 instructions, with opmasks, zeroing, broadcasts, embedded rounding and at each vector length, agree with the Xeon in results, MXCSR flags and faults, interpreted and translated: `go test -run TestEVEXGolden ./internal/x64`.
- AArch64 floating-point extensions were checked against an Apple M4.
- Random differential tests compare both translators with the interpreter, and random programs with the hardware.
- `TestCPULevels` runs a program built for each CPU level and compares its output with what an AMD EPYC, an Intel Xeon and an Apple M4 printed.
- `TestNative` compares an interpreted boot with a translated one.
- Litmus tests check the order of memory accesses among CPUs that run at once: outcomes that the order forbids must never come out, and a test that sees one fails with what came out and how often. `TestLitmus` in `internal/x64` runs MP, LB, SB, IRIW, 2+2W, S and message passing through vectors and through REP STOSB and MOVSB as x86-64 code on 2 or 4 CPUs over one memory, translated and interpreted. `TestOrderedAccesses` and `TestOrderedEVEX` go through the code that random programs and the EVEX cases translate to, and check that every access to guest memory has its ordering. `TestGuestLitmus` runs [`testdata/litmus.c`](testdata/litmus.c), built for both architectures, with a sequence lock and a lock-free queue as well, on 2 and 4 guest CPUs. Only ARM64 hardware can show what a weaker order lets out: QEMU on an x86-64 host keeps x86-64's order (and does not keep an AArch64 STLR before a later LDAR, which fails the AArch64 build's `SB+STLR+LDAR` there). See [Development](#development) for how to run them.

## Environment variables

A program that embeds Roomette needs none of these: by default Roomette goes by what the host has. They are for the person who runs it. `Run` fails for a value that it does not know.

`ROOMETTE_ACCEL` is what runs programs of the host's architecture ([direct execution](#direct-execution)):

| Value | Effect |
| --- | --- |
| `auto` | The default. A backend where the host has one that suits the guest, together with the translators, and else the translators alone. |
| `off` | The translators alone, also where the program selects a backend. |
| `on` | As `auto`, but `Run` fails where no backend can start, and says why. |

`ROOMETTE_DEBUG` is a list of settings with commas between them, to find a fault or to measure: `ROOMETTE_DEBUG=stats=1,x64level=v3`.

| Setting | Effect |
| --- | --- |
| `direct=1` | With a backend, run every program of the host's architecture [directly](accel/README.md#programs-that-change-sides), also one that is faster translated. |
| `interpret=all` | Run all guest user code in the Go interpreters. `x64` interprets x86-64 code alone, and `mirror` all of it on a copy of the guest's memory, as the browser host does (one CPU). |
| `stats=1` | Print what was translated and handed back, by instruction kind (`stats=2`: by instruction), and time the run: translated code, translation, the kernel and each host call, with per-disk I/O. On macOS trust these over a CPU profile, which overcounts code that enters the kernel often. |
| `strace=1`, `<file>` | Print the system calls of the guest's programs as the host sees them, as `strace -f` would, to standard error or to the file: `[task 3] arm64 openat(-100, "/etc/passwd", 0x80000, 0) = 3 <0.000006>`. A line is printed when the call has returned, with the time it took; strings that are paths are read from the program's memory. The host does not know process IDs: a task is numbered by its register frame, which a task that begins after another ended may have again. A call that a signal's handler interrupts ends in `= ? (goes on at <address>)`. Names come from `tools/sysnames`. The name of the file has no comma. |
| `perfmap=1` | Name the code that the process makes in `/tmp/perf-<pid>.map`, for `perf report` and other profilers that read such maps (samply, for one): the kernel's functions as `kernel:<name>`, and each block of translated code as `arm64:<address>` or `x86-64:<address>`, by the guest's address of its first instruction. It slows translation down: a block is a line of the file. On macOS, `go run ./tools/profile -- <program>` runs a program with it set, samples it with `sample` and lists where its time went; `go run ./tools/disasm <function>` shows the machine code of a kernel function with its WebAssembly instructions. |
| `codecache=<MiB>` | Code cache size, from 1 to 1024: of the cache that a guest's CPUs share, or of each CPU's with `sharecode=0`. The defaults are 128 MiB for AArch64 guests, and for x86-64 guests 120 MiB on ARM64 hosts and 256 MiB on x86-64 hosts. The x86-64 cache is mapped when the first x86-64 program runs. |
| `sharecode=0` | Give each CPU of a guest with several code caches of its own, which hold what that CPU translated, instead of the caches that they share. |
| `x64level=v3`, `v4` | Offer x86-64 guests x86-64-v3, or x86-64-v4 as well, whatever the host has. Unset, they get x86-64-v4 where the host's processor has AVX-512 and x86-64-v3 elsewhere. |
| `x64order=tso`, `scalar`, `relaxed`, `turns` | How x86-64 code on several CPUs of an ARM64 host orders its memory accesses. `tso`, the default, keeps x86-64's order. `scalar` keeps it for general registers and leaves the loads and stores of vector registers and of repeated MOVS and STOS without barriers, as FEX-Emu does by default: a program whose threads hand each other data through vectors may then see it out of order. `relaxed` orders only LOCK-prefixed instructions, XCHG and the fences, which breaks programs that release a lock with a plain store, and is there to measure. `turns` has a guest's CPUs take turns at x86-64 code on any host, which orders everything. |
| `x64flags=fast`, `exact` | What a fault in translated x86-64 code leaves in the arithmetic flags that the program sets again before it reads them. `fast`, the default, leaves anything there: only a signal handler or a debugger that looks at those flags can tell. `exact` leaves what the processor would have, and takes about 7 % more time on an Intel Xeon (busybox `sort`, `gzip`, `sha256sum` and a shell loop) and up to 3 % more instructions on ARM64 hosts. |

A backend runs no guest with `interpret=all`, `interpret=mirror` or `stats`: `auto` then leaves it to the interpreters or the translators. The tests have variables of their own, which their comments describe; `ROOMETTE_A64_TESTS=<dir>` names the directory of the upstream static AArch64 instruction-test programs for `TestNativeInstructions`.

The kernel command line takes `kw.isa=` and `kw.x86isa=` to offer guests fewer features than the bundle has.

## Limitations

- macOS on ARM64, and Linux on ARM64 and x86-64, are tested. KVM has not run on an Intel CPU, or on an ARM64 host whose pages are not of 4 KiB. The Windows builds and macOS on x86-64 compile but have never run.
- On Windows all of a guest's memory counts against what the system can commit from the moment the guest starts, touched or not, so a guest cannot have more memory than the host has in RAM and page file together.
- With one CPU, the default, all guest threads share it. With several (`Config.CPUs`), guest code runs on all of them at once, with two exceptions that take turns instead: a guest that runs on the interpreters alone (`ROOMETTE_DEBUG=interpret=all`), and a build with Go's race detector. x86-64 code on ARM64 hosts keeps x86-64's order of memory accesses there with barriers and ordered accesses, which a guest with one CPU does without; `ROOMETTE_DEBUG=x64order=turns` has it take turns as it did before. Its masked stores (VMASKMOV, VPMASKMOV, MASKMOVDQU, and AVX-512's with an opmask) are the interpreter's then, as translated code would write back the bytes that the mask leaves out over what another CPU stored there. Atomic operations on 16 bytes, or on operands that are misaligned or span two pages, stop the other CPUs for one instruction. On ARM64 hosts a guest with several CPUs runs LOCK-prefixed x86-64 instructions in the interpreter, except ADD, SUB, AND, OR, XOR, INC, DEC, NOT, XCHG, XADD, CMPXCHG, and BTS, BTR and BTC of a constant bit, on an operand aligned to its size, which translated code does with the host's atomic instructions (ARMv8.1 LSE). A thread that writes code into a page while threads on other CPUs run code from the same page, as a JIT compiler's may, stores through the interpreter, far slower than translated code does, and leaves the others alone unless it changes code of theirs. If it keeps storing, it stores freely after a while and their code from that page runs slower instead: each block is compared with the page before each run, and no block leads straight to another.
- A Java virtual machine, which compiles while it runs, is the slowest workload: its interpreter goes through the block-entry cache for every bytecode. `-XX:TieredStopAtLevel=1` shortens its start.
- x87, MMX, system calls and string instructions other than repeated MOVS and STOS run in the x86-64 interpreter. On x86-64 hosts so do AVX gathers and masked moves; on ARM64 hosts signed divisions whose dividend has an upper half, VCVTPS2PH, VDPPS, VDPPD, horizontal sums and the approximations.
- A guest offered fewer features than the bundle has (`kw.x86isa`) runs its x86-64 code on the interpreter alone. With `kw.isa`, one that lacks a floating-point extension or one of the eight ARMv8.0 optional extensions runs its AArch64 code on the interpreter alone; the others can be turned off one by one.
- Translated SSE code on ARM64 hosts takes floating-point exceptions from FPSR, which also reports a denormal input where x86-64 does not. A host without FEAT_AFP, such as Apple M1 or Graviton 2, reports no denormal input at all, and may report an invalid operation that x86-64 does not where a fused multiply-add's result is a NaN.
- Flags that nothing reads any more may differ in a signal handler's context from what the processor would have left (`ROOMETTE_DEBUG=x64flags=exact` keeps those of x86-64 programs). Code the kernel writes into a page is seen when the kernel flushes the mapping, as it does for `ptrace`, but not after a plain `read` into memory that code already ran from.
- A share serves a request on the guest CPU that makes it, and that CPU waits for the host's file system: a directory on a slow drive holds it for as long.
- A system call crosses from compiled kernel code into Go and from there into translated code, and back, so code that makes many system calls runs slower. Reading the clock is none: every program has the kernel's vDSO, of its own architecture, which reads the time that the kernel keeps and the counter that `CNTVCT_EL0` and `RDTSC` read, the host's monotonic nanoseconds. On Capybara with an x86-64 CPU, `RDTSC` reads the CPU's own counter, of which the vDSO makes the same nanoseconds. `clock_gettime` takes about 85 ns on a 4-core x86-64 host, against some 300 ns as a system call. That counter stops while the host sleeps, and the guest's wall clock with it: the host looks every second, and the guest's kernel sets its wall clock to the host's within about a second of the host waking, or of the host's clock being set. A program sees the clock step then, as it would under NTP.
- An x86-64 host has fewer registers to spare than an AArch64 guest uses, so most AArch64 guest registers live in memory there.
- cgroup2 has no io, hugetlb, RDMA or misc controller, and there is no cgroup v1. A task that a new `cpuset.cpus` leaves out moves to one of its CPUs when it next returns to user mode, so one that sleeps in the kernel stays where it was until it wakes. The memory controller makes page faults and writes to tmpfs about a tenth slower, and costs 8 bytes of every 4 KiB of the guest's memory ([the kernel's README](tools/kernel/README.md#port-history)).
- SVE2, SME and MTE are not implemented. AVX-512's gathers and scatters run on the interpreter, and so do VRCP14 and VRSQRT14 on processors whose approximations are not the interpreter's.

## Development

```sh
go test ./...            # boots real guests
task roomette:build      # rebuild bundle/roomette.wasm and roomette32.wasm from source
task cpu:test            # compare both guest CPUs with hardware references
task checklocks          # check the lock annotations (gVisor's checklocks)
task syscalls            # gVisor's system call tests in guests
```

Fields that a lock guards say so, `// +checklocks:mu`, and so do functions whose caller holds one, `// +checklocks:d.mu`; `task checklocks` (`python3 tools/checklocks/run.py`) builds gVisor's analyzer and reports every access without the lock. Go's race detector cannot stand in for it: a `-race` build has the guest's CPUs take turns. The analyzer reads one field per line: a line of several names shifts the annotations after it. It cannot follow a closure that runs under its caller's lock, so code that holds a lock calls methods instead.

`task syscalls` (`python3 tools/syscalls/run.py`) runs [gVisor's system call tests](https://github.com/google/gvisor/tree/master/test/syscalls) in guests: some 260 programs of googletest cases, each for a part of Linux's system call interface as a program sees it, written against Linux's own behaviour. It fetches them at a pinned revision, reads their Bazel BUILD files as the Starlark that they are, and builds them in Docker as static programs for arm64 guests, or with `--arch x86_64` for x86-64 ones; then it runs each in a guest, several guests at once with `--jobs`, stops a test after its time and boots another guest if one stops. [skip.txt](tools/syscalls/skip.txt) lists the tests and cases that are not expected to pass, and why, and the run fails for any other; `--skips` prints the lines for the cases that failed. Patterns pick tests: `task syscalls -- 'pipe*' open_test`.

The kernel build requires Docker with BuildKit. It fetches a pinned Linux revision, the newest LLVM 23 from apt.llvm.org with lld's sources of the same commit, and boot tools from their original projects, applies Roomette's patches, and compiles Linux, the initramfs and the ext4 disk template with networking disabled. Clang cross-compiles the ARM64 boot utilities against musl. The build verifies the finished Wasm before replacing the embedded bundles: `roomette.wasm` for the Go host, and `roomette32.wasm`, the same kernel with its addresses lowered to 32 bits, for the browser. Go builds and tests use the checked-in artifact. [Kernel sources and build](tools/kernel)

The translators to WebAssembly are tested in Node against the interpreters (the environment is cleared because Go's WebAssembly loader limits its size):

```sh
GOOS=js GOARCH=wasm go test -c -o /tmp/a64.test ./internal/a64/wasm
cd internal/a64/wasm && env -i PATH="$PATH" node "$(go env GOROOT)/lib/wasm/wasm_exec_node.js" /tmp/a64.test
```

To measure AArch64 address translation, run the same Node command with `-test.run '^$' -test.bench '^BenchmarkWasmMemoryRuns$' -test.count=3` after `/tmp/a64.test`. Each loop makes four adjacent loads or stores. Compare `ns/loop` for a fixed address, a page boundary and an address that moves through a page.

The same for `./internal/x64/wasm`. `node examples/browser/e2e.cjs` boots the browser example in headless Chromium (Playwright) and checks the SDK there: the console, the ports, and disks that are there again after the page is loaded again. `cd browser && node --test` tests what keeps a disk in a file of the browser, against a file in memory, and the service worker that serves the guest's ports, against a guest of the test's own. To list the instructions that a translator still leaves to its interpreter, and to time translation:

```sh
WT_COVERAGE=1 go test -run WasmCoverage -v ./internal/a64/wasm ./internal/x64/wasm
go test -run '^$' -bench WasmTranslate ./internal/a64/wasm ./internal/x64/wasm
```

The litmus tests are ordinary tests, and need an ARM64 host, Linux or an Apple silicon Mac, to mean much. `ROOMETTE_LITMUS` is how many rounds each test runs, 4,000 by default (500 with `-short`) and 3,000 in the guest; more makes a stress test. `TestLitmusRelaxed` runs the translator's tests with the setting `x64order`'s `relaxed` and `scalar` and fails on nothing: on hardware it should log some forbidden outcomes, which shows that the tests can see them.

```sh
go test -run 'TestLitmus|TestOrdered|TestOrderCheck' -v ./internal/x64
go test -run TestGuestLitmus -v .
ROOMETTE_LITMUS=200000 go test -run 'TestLitmus$' -v ./internal/x64
ROOMETTE_LITMUS=100000 go test -run TestGuestLitmus -v -timeout 2h .
```

To run an x86-64 program, for example the Go assembler built as a static x86-64-v2 executable:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v2 go build -o /tmp/amd64-asm cmd/asm
go run ./examples/amd64 /tmp/amd64-asm -V
```

### Continuous integration

GitHub Actions runs two workflows on four of GitHub's hosted runners: Linux on x86-64 (`ubuntu-24.04`) and on ARM64 (`ubuntu-24.04-arm`), Windows on x86-64 (`windows-2025`) and macOS on x86-64 (`macos-15-intel`). Neither runs for a change of Markdown or the license alone, and either can be run by hand.

- [CI](.github/workflows/ci.yml), for pull requests each time they change and for pushes to main, vets and builds, boots an ARM64 guest and runs an x86-64 program in one, then runs `go test -short ./...` and `go test ./...` on each host. Its Compatibility job puts the hosts' results side by side, with what each failure printed, why tests were skipped and how long each package took, and compares them with the last run on main: a test that fails where it passed before is annotated on the run.
- [Bench](.github/workflows/bench.yml), for pushes to main and for pull requests with the label `bench`, times the commit against the one before it on each host: the workloads of [examples/bench](examples/bench) in ARM64 guests, in x86-64 guests on Ubuntu's static busybox, with four CPUs, the pods of a container runtime with sixteen too, and with the simd programs, and the Go benchmarks of `internal/kernel`, `internal/x64`, `internal/a64`, `zdisk` and `virtiofs`. Hosted runners differ from one another by more than most regressions, so both commits run in turns on the same runner, six times each, and benchstat compares them; the summary lists the changes of 10 % or more with p < 0.01, and slowdowns are annotated as warnings. `tools/ci/bench.sh BASE HEAD OUT [PROGRAMS]` does the same on any host with two checkouts, and `sh tools/ci/programs.sh PROGRAMS` builds the guest programs with Docker.

[tools/ci](tools/ci/main.go) turns `go test -json` and the timings into the summaries.

## Acknowledgements

Roomette was inspired by [unkernel](https://github.com/pithings/unkernel), which showed that Linux could boot as WebAssembly and run unmodified ARM64 programs. Thank you to Pooya Parsa and the unkernel contributors. Roomette's Linux port grew from theirs: many of the patches in [tools/kernel/patches/linux](tools/kernel/patches/linux) come from unkernel and keep their authors' notices. Roomette's boot scripts and AArch64 interpreter began from unkernel's and have since been rewritten.

Thank you to Jeremy Su and Pooya Parsa for their x86-64 user-mode work in unkernel ([PR #100](https://github.com/pithings/unkernel/pull/100)). Roomette's mixed-architecture Linux patches and register ABI start from it, and its segment-descriptor handling began from Jeremy's implementation.

Thank you to Joel Severin for [linux-wasm](https://github.com/joelseverin/linux-wasm), the original Linux port to WebAssembly and its linker work, on which all of this builds.

## License

Roomette's own code is licensed under the [MIT License](LICENSE), the whole Go host included. Files with their own SPDX header keep that license:

- **Embedded kernel.** Linux is GPL-2.0-only with the Linux syscall exception, and the CPU adapter is GPL-2.0-or-later. The initramfs includes BusyBox (GPL version 2); its boot scripts and `kwbox` are Roomette's own. [GPL version 2](bundle/LICENSE)

[Third-party notices](bundle/THIRD-PARTY.md)
