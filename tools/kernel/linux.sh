#!/usr/bin/env bash
# Build Roomette's Wasm port from the pristine Linux checkout in the inputs image.
set -euo pipefail
src=/linux
wrap=/build/kbuild-tools
real=/build/llvm-bin
while IFS= read -r patch; do
    git -C "$src" -c user.name=Roomette -c user.email=build@roomette.invalid \
        am --committer-date-is-author-date "/build/patches/linux/$patch"
done < patches/linux/series

# The contract between the kernel and the CPU adapter (cpu.c), which the
# series does not carry: the kernel has it only from here. Linux allocates
# the register/CPU frames. The Go host owns the translation caches.
install -m 644 include/kw_emu.h "$src/arch/wasm/include/asm/kw_emu.h"
mkdir -p "$wrap" "$real"
for tool in clang llvm-ar llvm-nm llvm-objcopy llvm-objdump llvm-ranlib llvm-readelf llvm-strip; do
    ln -s "/usr/lib/llvm-23/bin/$tool" "$real/$tool"
    ln -s /build/llvm-wrapper.py "$wrap/$tool"
done
ln -s /lld/bin/lld "$real/wasm-ld"
# The vDSOs are ELF, for arm64 and x86-64 (arch/wasm/vdso).
ln -s /lld/bin/lld "$real/ld.lld"
ln -s /build/llvm-wrapper.py "$wrap/ld.lld"
# Kbuild links its native helper programs with HOSTCC and -fuse-ld=lld.
ln -s /lld/bin/lld /usr/local/bin/ld.lld

export KBUILD_BUILD_USER=roomette KBUILD_BUILD_HOST=roomette
epoch=$(git -C "$src" log --format=%at | sort -nr | head -1)
KBUILD_BUILD_TIMESTAMP=$(LC_ALL=C date -u -d "@$epoch")
export KBUILD_BUILD_TIMESTAMP

# build <name> <flags of the CPU adapter> <configuration>...: one kernel, in
# /build/kernel-<name>, of the configurations taken together.
build() {
    local name=$1 flags=$2 out=/build/kernel-$1 cpu=/build/cpu-$1
    shift 2
    mkdir -p "$out" "$cpu"
    cat "$@" > "$cpu/defconfig"
    install -Dm 644 "$cpu/defconfig" "$src/arch/wasm/configs/roomette_${name}_defconfig"
    # shellcheck disable=SC2086
    clang --target=wasm64-unknown-unknown -O2 -ffreestanding $flags -Iinclude -c cpu.c -o "$cpu/cpu.o"
    llvm-ar rcs "$cpu/libcpu.a" "$cpu/cpu.o"
    KBUILD_BUILD_VERSION="go-$(sha256sum "$cpu/cpu.o" | cut -c1-12)"
    export KBUILD_BUILD_VERSION
    local kbuild=(make -C "$src" O="$out" ARCH=wasm LLVM="$wrap/" REAL_LLVM="$real/" CROSS_COMPILE=wasm64-unknown-unknown- HOSTCC=gcc KWEMU="$cpu/libcpu.a")
    "${kbuild[@]}" "roomette_${name}_defconfig"
    # Kconfig silently drops selections when a prerequisite is missing.
    awk '
        /^CONFIG_[[:alnum:]_]+=/ {
            key=$0; sub(/=.*/, "", key)
            if (NR==FNR) want[key]=$0; else have[key]=$0
        }
        /^# CONFIG_[[:alnum:]_]+ is not set$/ && NR==FNR { want[$2]="" }
        END { for (key in want) if (have[key] != want[key]) {
            print key ": expected " want[key] ", got " have[key] > "/dev/stderr"; bad=1
        }; exit bad }
    ' "$cpu/defconfig" "$out/.config"
    "${kbuild[@]}" -j"$(nproc)" vmlinux
    # Kbuild extracts .modinfo from the linked Wasm before it strips the image.
    grep -qx 'kernel/fs/ext4/ext4.ko' "$out/modules.builtin"
}

# The Go host's kernel is for several CPUs. Each CPU is an instance of the
# module on a thread of the host, and the instances share the memory, so
# the kernel and the CPU adapter are compiled with atomic instructions. The
# browser's kernel is for one CPU.
build smp "-matomics -mbulk-memory" roomette_defconfig smp.config
build up "" roomette_defconfig

# The kernel addresses its memory and its table with 64 bits. The Go host
# compiles it as it is. A WebAssembly engine checks every access to such a
# memory, so the browser's kernel has the addresses lowered to 32 bits, and
# with them at most 4 GiB of memory. Either lowering alone lowers both.
/opt/binaryen/bin/wasm-opt /build/kernel-smp/vmlinux -g -O2 -o /build/vmlinux.wasm
/opt/binaryen/bin/wasm-opt /build/kernel-up/vmlinux -g --memory64-lowering --table64-lowering -O2 -o /build/vmlinux32.wasm
