#!/usr/bin/env bash
# Build /usr/bin/kwbox for the guest. It uses no C library, so clang and
# ld.lld are all it needs.
set -euo pipefail
mkdir -p programs
# The programs that kwbox loopback hands to the kernel (BPF): the
# instructions of each, as an array of loopback.bpf.h. They have no data
# and nothing for a loader to fill in.
clang --target=bpfel -O2 -Wall -Werror -c guest/src/loopback.bpf.c -o programs/loopback.bpf.o
if llvm-readelf -S programs/loopback.bpf.o | grep -Eq ' \.(rel|data|bss|rodata)'; then
	echo "programs: loopback.bpf.c has data or relocations" >&2
	exit 1
fi
: > programs/loopback.bpf.h
for name in connect4 connect6 sendmsg4 sendmsg6 recvmsg4 recvmsg6 getpeername4 getpeername6; do
	llvm-objcopy -O binary --only-section="kw_$name" programs/loopback.bpf.o "programs/$name.bin"
	[ -s "programs/$name.bin" ] || { echo "programs: loopback.bpf.c has no $name" >&2; exit 1; }
	{
		echo "static const u8 bpf_$name[] __attribute__((aligned(8))) = {"
		od -An -v -tu1 "programs/$name.bin" | sed -e 's/[0-9][0-9]*/&,/g'
		echo "};"
	} >> programs/loopback.bpf.h
done
clang --target=aarch64-linux-gnu -O2 -ffreestanding -fno-stack-protector -fno-pic \
	-fno-asynchronous-unwind-tables -Iprograms -c guest/src/kwbox.c -o programs/kwbox.o
ld.lld -m aarch64elf -static -s -e _start -o programs/kwbox programs/kwbox.o
