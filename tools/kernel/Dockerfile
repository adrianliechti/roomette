FROM node:24-bookworm-slim@sha256:873f586f3794f52281bd039bf02c048a0be08fde619338f9941bad1eb6b34530 AS node
FROM ubuntu:24.04@sha256:562111b88caa79c71391c0c4d3c2114a7d5c35915c20561fd893cb1e07929e6b AS tools
ENV DEBIAN_FRONTEND=noninteractive
ARG LLVM_DEB=1:23.1.8~++20261201074025+07d1eed783f3-1~exp1~20261201194036.104
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl gnupg && \
    curl -fsSLo /tmp/llvm.key https://apt.llvm.org/llvm-snapshot.gpg.key && \
    gpg --dearmor -o /usr/share/keyrings/llvm.gpg /tmp/llvm.key && \
    echo 'deb [signed-by=/usr/share/keyrings/llvm.gpg] https://apt.llvm.org/noble/ llvm-toolchain-noble-23 main' > /etc/apt/sources.list.d/llvm.list && \
    apt-get update && apt-get install -y --no-install-recommends \
        clang-23="$LLVM_DEB" llvm-23-dev="$LLVM_DEB" libzstd-dev zlib1g-dev build-essential \
        cmake ninja-build flex bison bc m4 e2fsprogs=1.47.0-2.4~exp1ubuntu4.1 file git python3 xz-utils zstd
ENV PATH="/usr/lib/llvm-23/bin:$PATH"
COPY --from=node /usr/local/bin/node /usr/local/bin/node

FROM tools AS linux-source
# Linux stable v7.3.7.
ARG LINUX_REV=c75c928bb4af01748aa107d9fb254e7ac79c49a9
RUN git init -q /linux && git -C /linux fetch --depth=1 https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git "$LINUX_REV" && \
    git -C /linux checkout -q --detach FETCH_HEAD && test "$(git -C /linux rev-parse HEAD)" = "$LINUX_REV"

FROM tools AS llvm-source
# release/23.x at 23.1.8, the commit that apt.llvm.org builds clang-23 from. Only lld is patched.
ARG LLVM_REV=07d1eed783f3672af9c2d126a13339cad0fe0273
RUN git init -q /llvm && git -C /llvm remote add origin https://github.com/llvm/llvm-project.git && \
    git -C /llvm sparse-checkout set lld cmake libunwind/include && \
    git -C /llvm fetch --depth=1 --filter=blob:none origin "$LLVM_REV" && git -C /llvm checkout -q --detach FETCH_HEAD && \
    test "$(git -C /llvm rev-parse HEAD)" = "$LLVM_REV" && rm -rf /llvm/.git

FROM tools AS guest-tools
COPY fetch-tools.sh /tmp/
RUN sh /tmp/fetch-tools.sh

# All source and tool downloads end here. The remaining stages run without a network.
FROM llvm-source AS linker
COPY patches/llvm /patches/llvm
RUN --network=none cd /llvm && for patch in /patches/llvm/*.patch; do git apply "$patch" || exit 1; done && \
    cmake -S lld -B /lld -G Ninja -DCMAKE_BUILD_TYPE=Release \
        -DLLVM_DIR=/usr/lib/llvm-23/lib/cmake/llvm -DLLVM_INCLUDE_TESTS=OFF -DCMAKE_CXX_FLAGS=-I/llvm/libunwind/include && \
    cmake --build /lld --target lld -j4

FROM linux-source AS kernel
WORKDIR /build
COPY --from=linker /lld/bin/lld /lld/bin/lld
COPY --from=guest-tools /opt/binaryen /opt/binaryen
COPY patches/linux /build/patches/linux
COPY include /build/include
COPY cpu.c llvm-wrapper.py linux.sh roomette_defconfig smp.config /build/
RUN --network=none bash linux.sh

FROM guest-tools AS boot
WORKDIR /build
COPY --from=linker /lld/bin/lld /usr/local/bin/ld.lld
COPY guest /build/guest
RUN --network=none bash guest/initramfs.sh

FROM tools AS disk
WORKDIR /build
COPY datadisk.sh mke2fs.conf sparse.mjs /build/
RUN --network=none sh datadisk.sh

FROM tools AS bundle
WORKDIR /build
COPY --from=kernel /build/vmlinux.wasm /build/vmlinux32.wasm ./
COPY --from=boot /build/base.cpio .
COPY --from=disk /build/datadisk.gz .
COPY bundle.mjs verify.mjs memory.mjs ./
RUN --network=none node bundle.mjs vmlinux.wasm roomette.wasm && node verify.mjs roomette.wasm 64 several && \
    node bundle.mjs vmlinux32.wasm roomette32.wasm && node verify.mjs roomette32.wasm 32 one

FROM scratch AS artifact
COPY --from=bundle /build/roomette.wasm /build/roomette32.wasm /
