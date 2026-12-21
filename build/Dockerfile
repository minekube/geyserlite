# syntax=docker/dockerfile:1.25
#
# Builds two artifacts from the same Geyser source tree:
#   /out/geyserlite           — standalone ELF (drop-in for Geyser-Standalone.jar)
#   /out/libgeyserlite.so     — shared library (loaded by go/ and rust/ libraries)
#   /out/libgeyserlite.h      — auto-generated C header for the @CEntryPoint exports
#
# See build/flags.sh for the full flag set with annotations, and
# build/README.md ("Two native-image builds, one preparation stage") for why the
# stage graph is shaped this way.

ARG GRAALVM_IMAGE=ghcr.io/graalvm/native-image-community:25-ol9

# Native-image analysis workers for the standalone executable.
#
# Two, as upstream. Both runners this workflow uses (ubuntu-latest,
# ubuntu-24.04-arm) are 4 vCPU / 16 GiB, and the cold-build OOM is not the
# worker count: four, two and one worker all produced it (runs 49161709682,
# 49172862790, 49179987059), and serialising the analysis only doubled the build
# time. What the logs do show is where the memory goes — the analysis holds
# 8.0-8.4 GB of *live* data on the runs that die, against 4.5 GB on the runs that
# pass, with identical prep output (197 generated classes, 6 added, 209 updated).
# See build/flags.sh for the collector and heap-cap side of that.
ARG NI_PARALLELISM=2

# ── Preparation stage ────────────────────────────────────────────────────────
# Everything both artifacts need: the GraalVM toolchain, the Geyser clone at the
# pinned ref with our overlay/patches, the standalone shadow JAR, and the
# completed native-image metadata. It runs no native-image build of its own —
# the `image` and `shared` targets each compile their own artifact from here.
FROM ${GRAALVM_IMAGE} AS prep

# The GraalVM 25-ol9 image baked-in glibc-static 2.34-83 from @System,
# which depsolves against glibc-devel 2.34-83 only — but ol9_appstream
# has moved on to 2.34-231 and refuses to coexist. microdnf doesn't
# support --allowerasing, so we instead remove the stale static libs
# from @System first; the gcc/gcc-c++ install then pulls fresh devel
# packages from appstream cleanly.
# Neither artifact needs the stale static libc package. Both must support
# loading NetherNet's bundled libdatachannel JNI library at runtime.
RUN rpm -e --nodeps glibc-static libstdc++-static 2>/dev/null || true \
    && microdnf install -y --setopt=install_weak_deps=0 \
        git curl tar gzip findutils python3 \
        gcc gcc-c++ zlib-static \
    && microdnf clean all

WORKDIR /work
COPY build/geyser.version build/apply-overlay.sh build/flags.sh build/native-image-build.sh build/augment-annotation-reflect-config.py build/mark-reflect-unsafe.py build/validate-geyser-source.py ./build/
COPY build/overlay/   ./build/overlay/
COPY build/patches/   ./build/patches/
COPY build/agent-config/ ./build/agent-config/

# Apply overlay + patches to a fresh Geyser clone at the pinned ref.
RUN bash build/apply-overlay.sh

WORKDIR /work/build/.work/Geyser

# Build the standalone shadow JAR (input to both native-image builds).
RUN ./gradlew :standalone:shadowJar --no-daemon

# Geyser's annotation processor writes resource files listing classes that
# AnnotationUtils loads with Class.forName at runtime. Keep those classes
# reachable for both native-image targets using the exact pinned JAR's lists.
RUN python3 /work/build/augment-annotation-reflect-config.py \
      --jar bootstrap/standalone/build/libs/Geyser-Standalone.jar \
      --config-dir /work/build/.work/Geyser/agent-config

# Patch reflect-config to mark non-JDK classes as unsafe-allocated for Gson's UnsafeAllocator path.
RUN cp -R /work/build/.work/Geyser/agent-config /tmp/agent-config
RUN python3 /work/build/mark-reflect-unsafe.py --config-dir /tmp/agent-config

# ── Standalone executable ────────────────────────────────────────────────────
FROM prep AS builder
ARG NI_PARALLELISM

# Stage the JAR + agent-config into a flat build dir so native-image flags resolve cleanly.
WORKDIR /build
RUN cp /work/build/.work/Geyser/bootstrap/standalone/build/libs/Geyser-Standalone.jar ./ \
    && cp -r /tmp/agent-config ./

# Build the standalone executable.
#
# build/native-image-build.sh sources build/flags.sh, runs native-image with the
# bounded worker count and retries once if the analysis phase dies with
# OutOfMemoryError — the one failure class observed on cold caches that a fresh
# attempt clears. See that script and build/flags.sh for the measurements.
RUN bash /work/build/native-image-build.sh

# ── Shared library ───────────────────────────────────────────────────────────
# Built from `prep`, NOT from `builder`. While this stage was based on `builder`,
# building the `shared` target re-ran the executable's native-image build first,
# so one cold arm64 job compiled native-image twice and the 30-minute job
# timeout cancelled it mid-work (run 49161709682: cancelled 18 min into the
# second build). Each target now compiles exactly one artifact.
#
# The @CEntryPoint methods in build/overlay/geyserlite-native/.../GeyserBridge.java
# are picked up because the overlay registered that subproject in settings.gradle.kts.
FROM prep AS shared-builder
WORKDIR /work/build/.work/Geyser
RUN ./gradlew :geyserlite-native:nativeCompile --no-daemon \
    || (echo "geyserlite-native subproject build failed — see build/overlay/" && exit 1)

# Collect outputs. The generated project header is required: falling back to
# graal_isolate.h would produce an artifact that cannot satisfy the host ABI.
RUN NC=/work/build/.work/Geyser/geyserlite-native/build/native/nativeCompile \
    && mkdir -p /out \
    && cp "$NC/libgeyserlite.so" /out/libgeyserlite.so \
    && test -f "$NC/libgeyserlite.h" \
    && cp "$NC/libgeyserlite.h" /out/libgeyserlite.h

# Both executables use dynamic glibc to load NetherNet's JNI library. Stage
# zlib from the target platform for the same runtime on both architectures.
FROM debian:bookworm-slim AS runtime-deps
RUN mkdir -p /runtime-libs \
    && cp -L /usr/lib/*-linux-gnu/libz.so.1 /runtime-libs/libz.so.1 \
    && cp -L /lib/*-linux-gnu/libgcc_s.so.1 /runtime-libs/libgcc_s.so.1

# ── Output stage: minimal runnable image + permissions.yml ───────────────────
FROM gcr.io/distroless/base-debian12 AS image
COPY --from=builder /build/geyserlite /geyserlite
COPY --from=runtime-deps /runtime-libs/libz.so.1 /usr/lib/libz.so.1
COPY --from=runtime-deps /runtime-libs/libgcc_s.so.1 /usr/lib/libgcc_s.so.1
# permissions.yml moved upstream from bootstrap/standalone to core/
# (see GeyserMC/Geyser commit history). Pinning to the new location.
COPY --from=builder /work/build/.work/Geyser/core/src/main/resources/permissions.yml /permissions.yml
LABEL org.opencontainers.image.source="https://github.com/minekube/geyserlite"
LABEL org.opencontainers.image.description="GeyserMC built with GraalVM native-image — small, fast, embeddable"
ENTRYPOINT ["/geyserlite", "--nogui"]

# ── Output stage: just the shared library + header ───────────────────────────
FROM scratch AS shared
COPY --from=shared-builder /out/libgeyserlite.so /libgeyserlite.so
COPY --from=shared-builder /out/libgeyserlite.h  /libgeyserlite.h
