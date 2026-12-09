/*
 * kwbox loopback: the guest's loopback, shared with the host's. It is part
 * of kwbox.c, which includes it.
 *
 * What a program of the guest sends to its loopback, at a port that nothing
 * in the guest takes, goes to the host: the kernel runs the programs of
 * loopback.bpf.c for it, which this attaches to the root control group.
 *
 * What a program of the host sends to the host's loopback, at a port that a
 * program of the guest takes, comes here: the host opens the port on its
 * own loopback for each one that this reports, and brings every connection
 * and every flow of datagrams to it as a stream to this, which connects it
 * to the port on the guest's loopback. The guest's program has a peer on
 * its own loopback either way.
 *
 * The report is a line with all the ports whenever they change, "i t22 t8080
 * u53": i advertises idle UDP expiry, followed by the TCP ports that a socket listens on and the UDP ports that one
 * is bound to, at a loopback address or at all addresses. A UDP port from
 * 32768 is not reported: those are what the kernel gives the sockets that
 * ask for none, to send from. A UDP socket that has connected to a peer on
 * the loopback keeps its port: a service that takes its first peer for its
 * only one (nc -u -l) connects to the host's program so, and the host
 * closes a port that is reported no more, and the conversation with it. The
 * kernel gives a socket that connects there a loopback address for its own,
 * so one that connected to elsewhere is not at the loopback.
 *
 * A stream of the host begins with a line, "t4 8080": TCP or UDP (t, u),
 * the family that the host's program used (4, 6) and the port. The port is
 * tried on that family's loopback address first, 127.0.0.1 or ::1, and
 * then on the other's. What follows is the connection's bytes, or for UDP
 * the datagrams of one program of the host, each after its length in two
 * bytes, the higher first. For UDP the host may append an idle time in
 * milliseconds to the opening line.
 */

#include "loopback.bpf.h"

enum {
	SYS_umount2 = 39,
	SYS_mount = 40,
	SYS_clock_gettime = 113,
	SYS_kill = 129,
	SYS_setsockopt = 208,
	SYS_bpf = 280,
};

#define AF_NETLINK 16
#define AF_INET6 10
#define SOCK_DGRAM 2
#define SOCK_RAW 3
#define SOL_SOCKET 1
#define SO_PRIORITY 12
#define NETLINK_SOCK_DIAG 4
#define SOCK_DIAG_BY_FAMILY 20
#define NLMSG_ERROR 2
#define NLMSG_DONE 3
#define NLM_F_REQUEST 1
#define NLM_F_DUMP 0x300
#define INET_DIAG_SKV6ONLY 11
#define IPPROTO_TCP 6
#define IPPROTO_UDP 17
#define TCP_ESTABLISHED 1
#define TCP_CLOSE 7
#define TCP_LISTEN 10
#define POLLIN 1
#define POLLERR 8
#define POLLHUP 16
#define SIGKILL 9
#define CLOCK_MONOTONIC 1

/* The host's port for the report and the guest's for the host's streams:
 * loopbackReport and loopbackRelay of roomette's loopback.go. */
#define LOOPBACK_REPORT 0x6b770001u
#define LOOPBACK_RELAY 0x6b770002u
/* The priority of the relays' sockets, which the kernel's programs leave
 * alone (PRIORITY of loopback.bpf.c): a connection that the host brings
 * here is not sent back to the host when the guest's program is gone. A
 * priority and not a mark (SO_MARK), which rule sets match: kube-proxy
 * masquerades what has the bit 0x4000, which "kwbo" has, and then drops it
 * as a stranger to the loopback. Nothing on the loopback reads a priority. */
#define KWBOX_PRIORITY 0x6b77626fu
/* The first of the ports that the kernel gives to sockets that ask for
 * none (net.ipv4.ip_local_port_range). */
#define EPHEMERAL 32768
#define UDP_BOUND (1u << TCP_CLOSE | 1u << TCP_ESTABLISHED)

/* Addresses in the network's byte order, as loopback.bpf.c has them. */
#define IP4(a, b, c, d) ((u32)(a) | (u32)(b) << 8 | (u32)(c) << 16 | (u32)(d) << 24)

/* The compiler may ask for these two by name. */
__attribute__((used, noinline, optnone)) void *memset(void *p, int c, u64 n)
{
	u8 *b = p;

	while (n--)
		*b++ = (u8)c;
	return p;
}

__attribute__((used, noinline, optnone)) void *memcpy(void *to, const void *from, u64 n)
{
	u8 *t = to;
	const u8 *f = from;

	while (n--)
		*t++ = *f++;
	return to;
}

/* BPF_PROG_LOAD and BPF_PROG_ATTACH of bpf(2), as far as this sets them. */
struct bpf_load {
	u32 prog_type, insn_cnt;
	u64 insns, license;
	u32 log_level, log_size;
	u64 log_buf;
	u32 kern_version, prog_flags;
	char prog_name[16];
	u32 prog_ifindex, expected_attach_type;
	u8 rest[56];
};

struct bpf_attach {
	u32 target_fd, attach_bpf_fd, attach_type, attach_flags;
	u8 rest[112];
};

#define BPF_PROG_LOAD 5
#define BPF_PROG_ATTACH 8
#define BPF_PROG_TYPE_CGROUP_SOCK_ADDR 18
#define BPF_F_ALLOW_MULTI 2

/* hooks attaches the programs of loopback.bpf.c: to the root of the
 * control groups, which every program of the guest is in. */
static int hooks(void)
{
	static const struct {
		const char *name;
		const u8 *insns;
		u32 size, attach; /* enum bpf_attach_type */
	} programs[] = {
		{"connect4", bpf_connect4, sizeof(bpf_connect4), 10},
		{"connect6", bpf_connect6, sizeof(bpf_connect6), 11},
		{"sendmsg4", bpf_sendmsg4, sizeof(bpf_sendmsg4), 14},
		{"sendmsg6", bpf_sendmsg6, sizeof(bpf_sendmsg6), 15},
		{"recvmsg4", bpf_recvmsg4, sizeof(bpf_recvmsg4), 19},
		{"recvmsg6", bpf_recvmsg6, sizeof(bpf_recvmsg6), 20},
		{"getpeername4", bpf_getpeername4, sizeof(bpf_getpeername4), 29},
		{"getpeername6", bpf_getpeername6, sizeof(bpf_getpeername6), 30},
	};
	static char log[16384];
	i64 group, fd, r;
	u32 i, n;

	group = sys(SYS_openat, AT_FDCWD, (i64)"/sys/fs/cgroup", O_RDONLY | O_DIRECTORY | O_CLOEXEC, 0);
	if (group < 0)
		return fail("/sys/fs/cgroup", group);
	for (i = 0; i < sizeof(programs) / sizeof(programs[0]); i++) {
		struct bpf_load load;
		struct bpf_attach attach;

		memset(&load, 0, sizeof(load));
		load.prog_type = BPF_PROG_TYPE_CGROUP_SOCK_ADDR;
		load.insn_cnt = programs[i].size / 8;
		load.insns = (u64)programs[i].insns;
		load.license = (u64) "MIT";
		load.expected_attach_type = programs[i].attach;
		for (n = 0; programs[i].name[n] && n < sizeof(load.prog_name) - 1; n++)
			load.prog_name[n] = programs[i].name[n];
		fd = sys(SYS_bpf, BPF_PROG_LOAD, (i64)&load, sizeof(load), 0);
		if (fd < 0) {
			/* Once more, for what the kernel has against it. */
			load.log_level = 1;
			load.log_size = sizeof(log) - 1;
			load.log_buf = (u64)log;
			sys(SYS_bpf, BPF_PROG_LOAD, (i64)&load, sizeof(load), 0);
			for (n = 0; n < sizeof(log) - 1 && log[n]; n++)
				;
			sys(SYS_write, 2, (i64)log, n, 0);
			return fail(programs[i].name, fd);
		}
		memset(&attach, 0, sizeof(attach));
		attach.target_fd = (u32)group;
		attach.attach_bpf_fd = (u32)fd;
		attach.attach_type = programs[i].attach;
		attach.attach_flags = BPF_F_ALLOW_MULTI;
		r = sys(SYS_bpf, BPF_PROG_ATTACH, (i64)&attach, sizeof(attach), 0);
		sys(SYS_close, fd, 0, 0, 0);
		if (r < 0)
			return fail(programs[i].name, r);
	}
	sys(SYS_close, group, 0, 0, 0);
	return 0;
}

/* The sockets of the guest, as ss(8) asks the kernel for them. */
struct nlmsghdr {
	u32 len;
	unsigned short type, flags;
	u32 seq, pid;
};

struct inet_diag_sockid {
	unsigned short sport, dport;
	u32 src[4], dst[4], ifindex, cookie[2];
};

struct inet_diag_req {
	u8 family, protocol, ext, pad;
	u32 states;
	struct inet_diag_sockid id;
};

struct inet_diag_msg {
	u8 family, state, timer, retrans;
	struct inet_diag_sockid id;
	u32 expires, rqueue, wqueue, uid, inode;
};

/* A bit for each port that a socket of the guest takes on the loopback of
 * IPv4 and of IPv6, for TCP and for UDP. */
enum { TCP4, TCP6, UDP4, UDP6 };
static u8 taken[4][8192];

static int has(int set, u32 port)
{
	return taken[set][port >> 3] >> (port & 7) & 1;
}

/* take notes one socket. A socket at all addresses of IPv6 takes those of
 * IPv4 too, unless it was told not to. */
static void take(const struct inet_diag_msg *m, u32 size, int udp)
{
	const u32 *a = m->id.src;
	u32 port = (u32)(m->id.sport >> 8 | (m->id.sport & 0xff) << 8), off;
	int v4 = 0, v6 = 0;

	if (!port || (udp && port >= EPHEMERAL))
		return;
	if (m->family == AF_INET) {
		v4 = a[0] == 0 || a[0] == IP4(127, 0, 0, 1);
	} else if (m->family == AF_INET6 && a[0] == 0 && a[1] == 0) {
		if (a[2] == 0 && a[3] == 0) {
			v4 = v6 = 1;
			for (off = sizeof(*m); off + 4 <= size;) {
				const u8 *attr = (const u8 *)m + off;
				u32 len = (u32)(attr[0] | attr[1] << 8), type = (u32)(attr[2] | attr[3] << 8);

				if (len < 4 || off + len > size)
					break;
				if (type == INET_DIAG_SKV6ONLY && len >= 5 && attr[4])
					v4 = 0;
				off += (len + 3) & ~3u;
			}
		} else if (a[2] == 0 && a[3] == IP4(0, 0, 0, 1)) {
			v6 = 1;
		} else if (a[2] == IP4(0, 0, 0xff, 0xff) && a[3] == IP4(127, 0, 0, 1)) {
			v4 = 1;
		}
	}
	if (v4)
		taken[udp ? UDP4 : TCP4][port >> 3] |= (u8)(1 << (port & 7));
	if (v6)
		taken[udp ? UDP6 : TCP6][port >> 3] |= (u8)(1 << (port & 7));
}

struct udp_peer {
	unsigned short service, relay; /* network byte order */
	int v6, found;
};

/* A dual-stack IPv6 socket can connect to an IPv4 relay. */
static int onloop(const u32 *a, int family, int v6)
{
	if (family == AF_INET)
		return !v6 && a[0] == IP4(127, 0, 0, 1);
	return family == AF_INET6 && !a[0] && !a[1] &&
	       (v6 ? a[2] == 0 && a[3] == IP4(0, 0, 0, 1) :
	             a[2] == IP4(0, 0, 0xff, 0xff) && a[3] == IP4(127, 0, 0, 1));
}

/* sockets takes the sockets for the report, or looks for a particular
 * connected socket when a relay has been idle. */
static i64 sockets(i64 nl, int family, int protocol, u32 states, struct udp_peer *peer)
{
	static u8 buf[32768];
	struct {
		struct nlmsghdr h;
		struct inet_diag_req r;
	} ask;
	i64 n;
	u32 off;

	memset(&ask, 0, sizeof(ask));
	ask.h.len = sizeof(ask);
	ask.h.type = SOCK_DIAG_BY_FAMILY;
	ask.h.flags = NLM_F_REQUEST | NLM_F_DUMP;
	ask.r.family = (u8)family;
	ask.r.protocol = (u8)protocol;
	ask.r.states = states;
	if (peer) {
		ask.r.id.sport = peer->service;
		ask.r.id.dport = peer->relay;
	}
	if ((n = sys(SYS_write, nl, (i64)&ask, sizeof(ask), 0)) < 0)
		return n;
	for (;;) {
		if ((n = sys(SYS_read, nl, (i64)buf, sizeof(buf), 0)) < 0) {
			if (n == -4)
				continue;
			return n;
		}
		for (off = 0; off + sizeof(struct nlmsghdr) <= (u32)n;) {
			const struct nlmsghdr *h = (const struct nlmsghdr *)(buf + off);

			if (h->len < sizeof(*h) || h->len > (u32)n - off)
				return -5;
			if (h->type == NLMSG_DONE)
				return 0;
			if (h->type == NLMSG_ERROR)
				return h->len >= sizeof(*h) + 4 ? *(const int *)(h + 1) : -5;
			if (h->type == SOCK_DIAG_BY_FAMILY && h->len >= sizeof(*h) + sizeof(struct inet_diag_msg)) {
				const struct inet_diag_msg *m = (const struct inet_diag_msg *)(h + 1);
				if (!peer)
					take(m, h->len - (u32)sizeof(*h), protocol == IPPROTO_UDP);
				else if (m->id.sport == peer->service && m->id.dport == peer->relay &&
				         onloop(m->id.src, family, peer->v6) && onloop(m->id.dst, family, peer->v6))
					peer->found = 1;
			}
			off += (h->len + 3) & ~3u;
		}
	}
}

static int all(i64 fd, const u8 *p, u64 n)
{
	i64 w;

	for (; n; p += w, n -= (u64)w)
		if ((w = sys(SYS_write, fd, (i64)p, (i64)n, 0)) <= 0)
			return 0;
	return 1;
}

static int full(i64 fd, u8 *p, u64 n)
{
	i64 r;

	for (; n; p += r, n -= (u64)r)
		if ((r = sys(SYS_read, fd, (i64)p, (i64)n, 0)) <= 0)
			return 0;
	return 1;
}

/* report looks for the ports and tells the host when they are not what it
 * told last. It gives 0 when the host is gone. */
static int report(i64 nl, i64 to)
{
	static u8 line[2][65536];
	static u32 size[2], now;
	u8 *l = line[now ^= 1];
	u32 n = 0, port, i;
	int udp;

	memset(taken, 0, sizeof(taken));
	/* A kernel without UDP's part of this reports TCP's ports alone. */
	if (sockets(nl, AF_INET, IPPROTO_TCP, 1u << TCP_LISTEN, 0) < 0 || sockets(nl, AF_INET6, IPPROTO_TCP, 1u << TCP_LISTEN, 0) < 0)
		return 1;
	/* A UDP socket that is connected counts as established. */
	if (sockets(nl, AF_INET, IPPROTO_UDP, UDP_BOUND, 0) < 0 || sockets(nl, AF_INET6, IPPROTO_UDP, UDP_BOUND, 0) < 0)
		memset(taken[UDP4], 0, 2 * sizeof(taken[0]));
	l[n++] = 'i'; /* this guest checks idle UDP relays */
	for (udp = 0; udp < 2; udp++) {
		for (port = 1; port < 65536 && n < sizeof(line[0]) - 16; port++) {
			char d[5];
			u32 v = port;

			if (!has(udp ? UDP4 : TCP4, port) && !has(udp ? UDP6 : TCP6, port))
				continue;
			if (n)
				l[n++] = ' ';
			l[n++] = udp ? 'u' : 't';
			i = 0;
			do
				d[i++] = (char)('0' + v % 10);
			while (v /= 10);
			while (i)
				l[n++] = (u8)d[--i];
		}
	}
	l[n++] = '\n';
	size[now] = n;
	if (n == size[now ^ 1]) {
		for (i = 0; i < n && l[i] == line[now ^ 1][i]; i++)
			;
		if (i == n)
			return 1;
	}
	return all(to, l, n);
}

/* local is a socket of the relay, connected to a port of the guest's
 * loopback. */
static i64 local(int type, int v6, u32 port)
{
	struct {
		unsigned short family, port;
		u32 flow;
		u8 addr[16];
		u32 scope;
	} to6 = {AF_INET6, (unsigned short)(port >> 8 | port << 8), 0, {[15] = 1}, 0};
	struct sockaddr_in to4 = {AF_INET, (unsigned short)(port >> 8 | port << 8), {127, 0, 0, 1}, {0}};
	u32 priority = KWBOX_PRIORITY;
	i64 fd = sys(SYS_socket, v6 ? AF_INET6 : AF_INET, type | SOCK_CLOEXEC, 0, 0), r;

	if (fd < 0)
		return fd;
	r = sys5(SYS_setsockopt, fd, SOL_SOCKET, SO_PRIORITY, (i64)&priority, sizeof(priority));
	if (r == 0)
		r = v6 ? sys(SYS_connect, fd, (i64)&to6, sizeof(to6), 0) : sys(SYS_connect, fd, (i64)&to4, sizeof(to4), 0);
	if (r < 0) {
		sys(SYS_close, fd, 0, 0, 0);
		return r;
	}
	return fd;
}

/* A service connected to our source port can receive only from this
 * socket. Keep it through idle intervals, until the service disconnects. */
static int keeps_peer(i64 udp, int v6, u32 port)
{
	unsigned short address[14];
	u32 len = sizeof(address);
	struct udp_peer peer = {.service = (unsigned short)(port >> 8 | port << 8), .v6 = v6};
	i64 nl, r4 = 0, r6 = 0;

	if (sys(SYS_getsockname, udp, (i64)address, (i64)&len, 0) < 0)
		return 1;
	peer.relay = address[1];
	if ((nl = sys(SYS_socket, AF_NETLINK, SOCK_RAW | SOCK_CLOEXEC, NETLINK_SOCK_DIAG, 0)) < 0)
		return 1;
	if (!v6)
		r4 = sockets(nl, AF_INET, IPPROTO_UDP, 1u << TCP_ESTABLISHED, &peer);
	if (!peer.found)
		r6 = sockets(nl, AF_INET6, IPPROTO_UDP, 1u << TCP_ESTABLISHED, &peer);
	sys(SYS_close, nl, 0, 0, 0);
	/* Retry a failed lookup, except when IPv6 diagnostics are absent
	 * (ENOENT or EAFNOSUPPORT). */
	return peer.found || r4 < 0 || (r6 < 0 && r6 != -2 && r6 != -97);
}

/* An idle interval starts again after a datagram in either direction.
 * Older hosts expire their streams themselves and give no interval. */
static void datagrams(i64 stream, i64 udp, int v6, u32 port, u32 idle)
{
	static u8 buf[2 + 65536];
	struct { int fd; short events, revents; } fds[2] = {{(int)stream, POLLIN, 0}, {(int)udp, POLLIN, 0}};
	i64 n;

	for (;;) {
		struct { i64 sec, nsec; } wait = {idle / 1000, (idle % 1000) * 1000000};
		n = sys5(SYS_ppoll, (i64)fds, 2, idle ? (i64)&wait : 0, 0, 0);
		if (n == -4)
			continue;
		if (n < 0)
			return;
		if (!n) {
			if (!keeps_peer(udp, v6, port))
				return;
			continue;
		}
		if (fds[0].revents) {
			if (!full(stream, buf, 2) || !full(stream, buf + 2, (u64)(buf[0] << 8 | buf[1])))
				return;
			sys(SYS_write, udp, (i64)(buf + 2), buf[0] << 8 | buf[1], 0);
		}
		if (fds[1].revents) {
			n = sys(SYS_read, udp, (i64)(buf + 2), 65535, 0);
			if (n == -4 || n == -111) /* interrupted, or the port refused what was sent */
				continue;
			if (n < 0)
				return;
			buf[0] = (u8)(n >> 8);
			buf[1] = (u8)n;
			if (!all(stream, buf, (u64)n + 2))
				return;
		}
	}
}

/* relay serves one stream of the host. */
static void relay(i64 stream)
{
	char line[32], *end;
	u32 n = 0, port, idle = 0;
	int udp, v6;
	i64 fd;

	do {
		if (n == sizeof(line) || sys(SYS_read, stream, (i64)(line + n), 1, 0) != 1)
			return;
	} while (line[n++] != '\n');
	if (n < 5 || (line[0] != 't' && line[0] != 'u') || (line[1] != '4' && line[1] != '6') || line[2] != ' ')
		return;
	udp = line[0] == 'u';
	v6 = line[1] == '6';
	for (end = line + 3; *end >= '0' && *end <= '9'; end++)
		;
	if (!number(line + 3, *end, &port) || !port || port > 65535 ||
	    (*end != '\n' && (*end != ' ' || !udp || !number(end + 1, '\n', &idle) || !idle)))
		return;
	if (udp) {
		/* A UDP socket connects whether or not one is there to take
		 * what it sends: the family is that of the socket that was. */
		if (!has(v6 ? UDP6 : UDP4, port) && has(v6 ? UDP4 : UDP6, port))
			v6 = !v6;
		if ((fd = local(SOCK_DGRAM, v6, port)) >= 0)
			datagrams(stream, fd, v6, port, idle);
		return;
	}
	if ((fd = local(SOCK_STREAM, v6, port)) < 0 && (fd = local(SOCK_STREAM, !v6, port)) < 0)
		return;
	/* A process for each direction: neither waits for the other. */
	if (child() == 0) {
		copy(fd, stream);
		return;
	}
	copy(stream, fd);
}

/* loopback: the programs for what the guest sends, and the service for
 * what the host does. It returns once both are there, and the service
 * runs on until the host is gone. */
static int loopback(void)
{
	struct {
		int fd;
		short events, revents;
	} fds[2];
	struct {
		i64 sec, nsec;
	} at, last = {0, 0}, wait;
	i64 to, ln, nl, pid, fd, r;

	command = "loopback";
	if (hooks())
		return 1;
	if ((to = vsock_connect(LOOPBACK_REPORT)) < 0)
		return fail("the host", to);
	if ((ln = vsock_listen(LOOPBACK_RELAY)) < 0)
		return fail("the port for the host", ln);
	if ((nl = sys(SYS_socket, AF_NETLINK, SOCK_RAW | SOCK_CLOEXEC, NETLINK_SOCK_DIAG, 0)) < 0)
		return fail("the sockets of the guest", nl);
	if ((pid = child()) < 0)
		return fail("fork", pid);
	if (pid)
		return 0;
	sys(SYS_setsid, 0, 0, 0, 0);
	reap(1);
	fds[0].fd = (int)ln;
	fds[0].events = POLLIN;
	fds[1].fd = (int)to;
	fds[1].events = POLLIN;
	for (;;) {
		sys(SYS_clock_gettime, CLOCK_MONOTONIC, (i64)&at, 0, 0);
		wait.sec = 0;
		wait.nsec = (last.sec + 1 - at.sec) * 1000000000 + last.nsec - at.nsec;
		if (wait.nsec <= 0 || wait.nsec > 1000000000) {
			if (!report(nl, to))
				return 0;
			last = at;
			wait.nsec = 1000000000 - 1;
		}
		fds[0].revents = fds[1].revents = 0;
		r = sys5(SYS_ppoll, (i64)fds, 2, (i64)&wait, 0, 0);
		if (r <= 0)
			continue;
		/* The host sends nothing: it has closed the stream, or is gone. */
		if (fds[1].revents)
			return 0;
		if (!(fds[0].revents & POLLIN))
			continue;
		if ((fd = sys(SYS_accept, ln, 0, 0, 0)) < 0)
			continue;
		if (child() == 0) {
			sys(SYS_close, ln, 0, 0, 0);
			sys(SYS_close, to, 0, 0, 0);
			sys(SYS_close, nl, 0, 0, 0);
			relay(fd);
			return 0;
		}
		sys(SYS_close, fd, 0, 0, 0);
	}
}
