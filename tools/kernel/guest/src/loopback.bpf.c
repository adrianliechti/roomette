/*
 * The guest's loopback, shared with the host's (kwbox loopback): programs
 * that the kernel runs when a program of the guest connects or sends to an
 * address (BPF, attached to the root control group). A TCP connection or a
 * UDP datagram to 127.0.0.1 or ::1, at a port that no socket of the guest is
 * bound to, goes to the host instead: to the address at which the guest's
 * network has the host's own loopback (roomette.HostIP, HostIPv6). What a
 * program of the guest listens on stays the guest's, whatever the host has
 * at that port.
 *
 * The program that asked sees none of it: the name of its peer
 * (getpeername) and the sender of a datagram (recvfrom) are the loopback
 * address that it used.
 *
 * A socket stays in the guest when its program bound it to a loopback
 * address itself, which no packet leaves the guest from, and when it has
 * the priority of kwbox's own relays, which bring the host's connections to
 * the guest's loopback and must not send them back.
 *
 * Only the guest's own network namespace shares its loopback. A container
 * with a network of its own (Docker's bridge) has a loopback of its own,
 * as its programs expect; one that runs in the guest's (--network host)
 * has the guest's, and the host's with it.
 *
 * Built for the kernel's interpreter with clang --target=bpfel; each
 * program is a section of its own, with no data and no relocations, so
 * that its instructions are all that kwbox has to hand to the kernel.
 */

typedef unsigned char u8;
typedef unsigned short u16;
typedef unsigned int u32;
typedef unsigned long long u64;

/* linux/bpf.h: what a program sees of the address and of the socket. */
struct bpf_sock {
	u32 bound_dev_if, family, type, protocol, mark, priority;
	u32 src_ip4, src_ip6[4], src_port;
	u16 dst_port, pad;
	u32 dst_ip4, dst_ip6[4], state;
	int rx_queue_mapping;
};

struct bpf_sock_addr {
	u32 user_family, user_ip4, user_ip6[4], user_port;
	u32 family, type, protocol;
	u32 msg_src_ip4, msg_src_ip6[4];
	struct bpf_sock *sk __attribute__((aligned(8)));
};

struct bpf_sock_tuple {
	union {
		struct {
			u32 saddr, daddr;
			u16 sport, dport;
		} ipv4;
		struct {
			u32 saddr[4], daddr[4];
			u16 sport, dport;
		} ipv6;
	};
};

static struct bpf_sock *(*const sk_lookup_tcp)(void *ctx, struct bpf_sock_tuple *t, u32 size, u64 netns, u64 flags) = (void *)84;
static struct bpf_sock *(*const sk_lookup_udp)(void *ctx, struct bpf_sock_tuple *t, u32 size, u64 netns, u64 flags) = (void *)85;
static long (*const sk_release)(void *sk) = (void *)86;
static u64 (*const get_netns_cookie)(void *ctx) = (void *)122;

#define SEC(name) __attribute__((section(name), used))
#define INLINE static inline __attribute__((always_inline))
#define CURRENT_NETNS (-1L)
#define IPPROTO_TCP 6
#define IPPROTO_UDP 17

/* Addresses as the kernel has them, in the network's byte order. */
#define IP4(a, b, c, d) ((u32)(a) | (u32)(b) << 8 | (u32)(c) << 16 | (u32)(d) << 24)
#define LOOP4 IP4(127, 0, 0, 1)
#define HOST4 IP4(192, 168, 127, 254)	    /* roomette.HostIP */
#define LOOP6_3 IP4(0, 0, 0, 1)		    /* ::1, its last word */
#define HOST6_0 IP4(0xfd, 0x4f, 0x80, 0x24) /* roomette.HostIPv6, fd4f:8024:e668::fe */
#define HOST6_1 IP4(0xe6, 0x68, 0, 0)
#define HOST6_3 IP4(0, 0, 0, 0xfe)
#define MAPPED_2 IP4(0, 0, 0xff, 0xff)	    /* ::ffff:a.b.c.d, an IPv4 address of an IPv6 socket */

/* KWBOX_PRIORITY of kwbox.c: SO_PRIORITY of the relays' sockets. */
#define PRIORITY 0x6b77626f

/*
 * bound is whether a socket of the guest takes what is sent to the port of
 * the guest's loopback: a TCP socket that listens, or a UDP socket that is
 * bound and not connected, at the loopback address or at all addresses, of
 * IPv4 or of IPv6. Either family counts for both, so that a program which
 * tries ::1 before 127.0.0.1 does not reach the host where the guest serves
 * the port over IPv4 only.
 *
 * A UDP socket that is connected counts for its peer alone, which the
 * sender's own port tells: a service of the guest that answers a datagram
 * of the host's sends to such a socket, a relay's (kwbox loopback), and
 * its answer is the relay's to take to the host, not the host's address's.
 */
INLINE int bound(struct bpf_sock_addr *ctx, u16 port)
{
	struct bpf_sock_tuple t;
	struct bpf_sock *sk = ctx->sk;
	int tcp = ctx->protocol == IPPROTO_TCP;
	u16 from = 0;

	/* The socket has its port in the host's byte order. */
	if (!tcp && sk)
		from = __builtin_bswap16((u16)sk->src_port);
	__builtin_memset(&t, 0, sizeof(t));
	t.ipv4.saddr = LOOP4;
	t.ipv4.daddr = LOOP4;
	t.ipv4.sport = from;
	t.ipv4.dport = port;
	if (tcp)
		sk = sk_lookup_tcp(ctx, &t, sizeof(t.ipv4), CURRENT_NETNS, 0);
	else
		sk = sk_lookup_udp(ctx, &t, sizeof(t.ipv4), CURRENT_NETNS, 0);
	if (sk) {
		sk_release(sk);
		return 1;
	}
	__builtin_memset(&t, 0, sizeof(t));
	t.ipv6.saddr[3] = LOOP6_3;
	t.ipv6.daddr[3] = LOOP6_3;
	t.ipv6.sport = from;
	t.ipv6.dport = port;
	if (tcp)
		sk = sk_lookup_tcp(ctx, &t, sizeof(t.ipv6), CURRENT_NETNS, 0);
	else
		sk = sk_lookup_udp(ctx, &t, sizeof(t.ipv6), CURRENT_NETNS, 0);
	if (sk) {
		sk_release(sk);
		return 1;
	}
	return 0;
}

/*
 * nested is whether the socket is in another network namespace than the
 * guest's first: the helper names that one when it is asked about none.
 */
INLINE int nested(struct bpf_sock_addr *ctx)
{
	return get_netns_cookie(ctx) != get_netns_cookie(0);
}

/* stays is whether the socket is one that never leaves the guest. */
INLINE int stays(struct bpf_sock_addr *ctx)
{
	struct bpf_sock *sk = ctx->sk;

	if (ctx->protocol != IPPROTO_TCP && ctx->protocol != IPPROTO_UDP)
		return 1;
	if (nested(ctx))
		return 1;
	if (!sk || sk->priority == PRIORITY)
		return 1;
	if (sk->src_ip4 == LOOP4)
		return 1;
	if (sk->src_ip6[0] == 0 && sk->src_ip6[1] == 0 &&
	    ((sk->src_ip6[2] == 0 && sk->src_ip6[3] == LOOP6_3) || (sk->src_ip6[2] == MAPPED_2 && sk->src_ip6[3] == LOOP4)))
		return 1;
	return 0;
}

/* to4 is connect and sendto of an IPv4 socket. */
INLINE int to4(struct bpf_sock_addr *ctx)
{
	if (ctx->user_ip4 != LOOP4 || stays(ctx) || bound(ctx, (u16)ctx->user_port))
		return 1;
	ctx->user_ip4 = HOST4;
	return 1;
}

/* to6 is those of an IPv6 socket, which may name an IPv4 address too. */
INLINE int to6(struct bpf_sock_addr *ctx)
{
	if (ctx->user_ip6[0] != 0 || ctx->user_ip6[1] != 0)
		return 1;
	if (ctx->user_ip6[2] == 0 && ctx->user_ip6[3] == LOOP6_3) {
		if (stays(ctx) || bound(ctx, (u16)ctx->user_port))
			return 1;
		ctx->user_ip6[0] = HOST6_0;
		ctx->user_ip6[1] = HOST6_1;
		ctx->user_ip6[3] = HOST6_3;
	} else if (ctx->user_ip6[2] == MAPPED_2 && ctx->user_ip6[3] == LOOP4) {
		if (stays(ctx) || bound(ctx, (u16)ctx->user_port))
			return 1;
		ctx->user_ip6[3] = HOST4;
	}
	return 1;
}

/* from4 and from6 name the host's loopback as the guest's program did. */
INLINE int from4(struct bpf_sock_addr *ctx)
{
	if (ctx->user_ip4 == HOST4 && !nested(ctx))
		ctx->user_ip4 = LOOP4;
	return 1;
}

INLINE int from6(struct bpf_sock_addr *ctx)
{
	if (nested(ctx))
		return 1;
	if (ctx->user_ip6[0] == HOST6_0 && ctx->user_ip6[1] == HOST6_1 && ctx->user_ip6[2] == 0 && ctx->user_ip6[3] == HOST6_3) {
		ctx->user_ip6[0] = 0;
		ctx->user_ip6[1] = 0;
		ctx->user_ip6[3] = LOOP6_3;
	} else if (ctx->user_ip6[0] == 0 && ctx->user_ip6[1] == 0 && ctx->user_ip6[2] == MAPPED_2 && ctx->user_ip6[3] == HOST4) {
		ctx->user_ip6[3] = LOOP4;
	}
	return 1;
}

SEC("kw_connect4") int connect4(struct bpf_sock_addr *ctx) { return to4(ctx); }
SEC("kw_connect6") int connect6(struct bpf_sock_addr *ctx) { return to6(ctx); }
SEC("kw_sendmsg4") int sendmsg4(struct bpf_sock_addr *ctx) { return to4(ctx); }
SEC("kw_sendmsg6") int sendmsg6(struct bpf_sock_addr *ctx) { return to6(ctx); }
SEC("kw_recvmsg4") int recvmsg4(struct bpf_sock_addr *ctx) { return from4(ctx); }
SEC("kw_recvmsg6") int recvmsg6(struct bpf_sock_addr *ctx) { return from6(ctx); }
SEC("kw_getpeername4") int getpeername4(struct bpf_sock_addr *ctx) { return from4(ctx); }
SEC("kw_getpeername6") int getpeername6(struct bpf_sock_addr *ctx) { return from6(ctx); }
