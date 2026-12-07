# The compiler for gVisor's system call tests, and the libraries that they
# link with, built from source at the versions that gVisor's MODULE.bazel
# names, as static libraries for the guest's architecture (ARCH: x86_64 or
# aarch64). run.py builds the tests with it.
FROM ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391
ARG ARCH=x86_64
ENV DEBIAN_FRONTEND=noninteractive
# The compiler for ARCH is $ARCH-linux-gnu-g++, whichever the machine that
# builds: on its own architecture that is the native g++.
RUN case "$ARCH" in x86_64) pkg=x86-64 ;; aarch64) pkg=aarch64 ;; *) echo "ARCH: x86_64 or aarch64" >&2; exit 1 ;; esac && \
    if [ "$(uname -m)" = "$ARCH" ]; then cxx="g++"; else cxx="g++-$pkg-linux-gnu"; fi && \
    apt-get update && apt-get install -y --no-install-recommends ca-certificates curl git cmake ninja-build python3 "$cxx" && \
    rm -rf /var/lib/apt/lists/* && "$ARCH-linux-gnu-g++" --version | head -1

WORKDIR /deps-src
RUN fetch() { curl -fsSL --retry 3 "$1" -o "$2" && echo "$3  $2" | sha256sum -c && mkdir "${2%.tar.gz}" && tar xzf "$2" -C "${2%.tar.gz}" --strip-components=1; } && \
    fetch https://github.com/abseil/abseil-cpp/releases/download/20260817.0/abseil-cpp-20260817.0.tar.gz abseil.tar.gz f7e05179df39c45434cad433f5783840bb3788ef322976f9138bc6b72b3a107d && \
    fetch https://github.com/google/googletest/releases/download/v1.18.0/googletest-1.18.0.tar.gz googletest.tar.gz 6e3191c1455468b3fc35a417fb565c1c5071aee1b7e7f85e30cf48a98d37d8b5 && \
    git init -q benchmark && git -C benchmark fetch -q --depth=1 https://github.com/google/benchmark.git a6b4a9f00b36c19af9997d68a1cf6e0b5b3d032c && \
    git -C benchmark checkout -q --detach FETCH_HEAD && test "$(git -C benchmark rev-parse HEAD)" = a6b4a9f00b36c19af9997d68a1cf6e0b5b3d032c

# The tests are static programs: the guest has no C library of its own to
# load them with.
RUN set -e; cross=; \
    if [ "$(uname -m)" != "$ARCH" ]; then cross="-DCMAKE_SYSTEM_NAME=Linux -DCMAKE_SYSTEM_PROCESSOR=$ARCH"; fi; \
    for lib in abseil googletest benchmark; do \
        cmake -S "$lib" -B "build-$lib" -G Ninja $cross -DCMAKE_BUILD_TYPE=Release -DCMAKE_INSTALL_PREFIX=/deps \
            -DCMAKE_C_COMPILER="$ARCH-linux-gnu-gcc" -DCMAKE_CXX_COMPILER="$ARCH-linux-gnu-g++" \
            -DCMAKE_CXX_STANDARD=17 -DCMAKE_PREFIX_PATH=/deps -DBUILD_SHARED_LIBS=OFF \
            -DABSL_PROPAGATE_CXX_STD=ON -DABSL_BUILD_TESTING=OFF -DABSL_USE_EXTERNAL_GOOGLETEST=OFF \
            -DBENCHMARK_ENABLE_TESTING=OFF -DBENCHMARK_ENABLE_WERROR=OFF -DBENCHMARK_ENABLE_INSTALL=ON; \
        cmake --build "build-$lib"; cmake --install "build-$lib"; \
    done; \
    rm -rf /deps-src/build-*
ENV ARCH=$ARCH
