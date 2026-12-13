#!/usr/bin/env bash
# Native-image flags for the standalone executable.
# Sourced by build/Dockerfile and mirrored where compatible by
# build/overlay/geyserlite-native/build.gradle.kts for the shared library.
# Each flag is annotated with what it does and what we measured it saving.
# See ../ROADMAP.md for the full memory journey.
#
# Usage:
#   source build/flags.sh
#   native-image "${NI_FLAGS_COMMON[@]}" -o geyserlite -jar Geyser-Standalone.jar

# Architecture-specific flags. Detected from `uname -m` so the same
# flags.sh works under both linux/amd64 and linux/arm64 buildx targets.
#
# Both Linux architectures use dynamic glibc. NetherNet loads its bundled JNI
# library at runtime; a static musl executable cannot dlopen that library.
case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*|Windows_NT)
        # Windows native-image uses MSVC; keep the .exe broadly usable.
        NI_MARCH="-march=compatibility"
        ;;
    *)
        case "$(uname -m)" in
            x86_64|amd64)
                NI_MARCH="-march=x86-64-v2"
                ;;
            aarch64|arm64)
                NI_MARCH="-march=armv8-a"
                ;;
            *)
                NI_MARCH="-march=compatibility"
                ;;
        esac
        ;;
esac

# Builder JVM heap for native-image. This is a *ceiling* the JVM commits
# lazily, not a target: a healthy cold build of Geyser 26.70 peaks around
# 4.7 GB. Keep it under ~90% of the CI runner's RAM (GitHub's hosted runners
# are 16 GiB) so the process still has room for its own non-heap allocations,
# code cache and the gcc children during linking.
#
# The lever for a run that exceeds the ceiling is --parallelism, not this value:
# peak analysis memory grows with the number of workers. build/Dockerfile bounds
# the executable build (ARG NI_PARALLELISM=2) and
# build/overlay/geyserlite-native/build.gradle.kts bounds the shared library the
# same way — four workers (`$(nproc)` on a 4 vCPU runner) exhausted this heap on
# both architectures (run 49161709682 and its rerun).
NI_BUILD_JVM_XMX="${NI_BUILD_JVM_XMX:-14g}"

# Flags used by the executable and mirrored where compatible by the .so build.
#
# Both suppressions below are false positives, kept deliberately:
#   SC2034 (appears unused) — this file is only ever `source`d; the array is
#     expanded by build/Dockerfile. shellcheck analyses one file at a time and
#     cannot see across that source boundary.
#   SC2054 (use spaces, not commas) — the commas are *inside* single
#     native-image flag values (e.g. --enable-url-protocols=https,http), not
#     element separators. Splitting on them would corrupt the flags.
# shellcheck disable=SC2034,SC2054
NI_FLAGS_COMMON=(
    # Reflection / JNI metadata captured by the tracing agent.
    -H:ConfigurationFileDirectories=agent-config

    # Bundle Geyser's runtime resources into the image. Without this,
    # the binary throws "Unable to find resource: custom-skulls.yml"
    # (and similar) because native-image discards classpath resources
    # by default. The patterns cover the YAML configs, JSON schemas,
    # mappings, language packs, and the embedded resource pack.
    '-H:IncludeResources=^(custom-skulls\.yml|permissions\.yml|.+\.json|.+\.properties|.+\.lang|.+\.dat|META-INF/services/.+|languages/.+|mappings/.+|bedrock/.+|assets/.+|.+\.mcpack|(linux|windows|macos)-[^/]+/native/libdatachannel-java\.(so|dll|dylib))$'

    # Don't fall back to bytecode at runtime if static analysis can't reach a method —
    # we want a true native binary, not a JVM wrapper.
    --no-fallback

    # Geyser fetches Mojang manifests over HTTPS at startup.
    --enable-url-protocols=https,http

    # Force log4j to initialize at build time so its ServiceLoader reflection
    # runs in the JVM (where reflection works) instead of native runtime
    # (where it doesn't, because of LambdaMetafactory hidden classes).
    # Also need terminalconsoleappender + jline + jansi (interactive
    # console layer that log4j2 wires up for Geyser-Standalone), plus
    # snakeyaml whose dynamic constructor synthesis hits the same
    # "hidden classes at runtime" wall.
    --initialize-at-build-time=org.apache.logging.log4j,net.minecrell.terminalconsoleappender,org.jline,org.fusesource.jansi,org.yaml.snakeyaml,java.awt.Color,com.sun.jna

    # Restore runtime initialization for the io.netty packages. Geyser 2808f7d pulls in
    # netty-codec-http (its new NetherNet/websocket transport), and that artifact ships
    # META-INF/native-image/io.netty/netty-codec-http/native-image.properties with
    # "--initialize-at-build-time=io.netty". That policy arrives with the dependency and
    # runs netty's static initializers during the build, where their slf4j loggers become
    # org.apache.logging.slf4j.Log4jLogger instances in the image heap — which native-image
    # rejects ("An object of type 'org.apache.logging.slf4j.Log4jLogger' was found in the
    # image heap"), reachable from io.netty.channel.ChannelInitializer.exceptionCaught.
    # Before that transitive metadata existed, GeyserLite never initialized io.netty at
    # build time; this flag is the explicit, package-wide restatement of that policy and
    # outranks the artifact's Args file.
    --initialize-at-run-time=io.netty

    # Override init policy for AWT internals that pull in headless toolkit state
    # we don't want frozen into the image.
    #
    # These keep the image building; they do NOT give it a working AWT. Player
    # skins use the GeyserLite pure-Java PNG patch instead, while unrelated
    # Geyser AWT paths remain unavailable. No combination of native-image flags
    # links AWT statically, and our single-file release omits its sibling libs.
    # Before adding
    # -Djava.awt.headless=true or shipping libawt*.so, read
    # "Why AWT cannot be enabled" in build/README.md — the experiment is already
    # written up there.
    --initialize-at-run-time=sun.awt.HeadlessToolkit,sun.awt.SunHints

    # Stricter image-heap policy. Catches accidentally retained mutable state at
    # build time. Slightly larger binary; cleaner image.
    --strict-image-heap

    # Architecture-specific baseline. x86-64-v2 covers every modern x86 host
    # (Fly machines, most VPSs); on aarch64 we use armv8-a, the standard
    # baseline.
    "$NI_MARCH"

    -O2

    # Baked-in default max heap. CI subprocess runs at 192m hit OOM in
    # Geyser bootstrap (right at the edge); 256m gives margin. The
    # earlier "fit in 256MB Fly VM" target is preserved at the rough
    # peak-RSS level (heap + native ≈ 200-260M observed); strict
    # 256MB-total deployments can override via -Xmx at runtime.
    -R:MaxHeapSize=256m

    -H:+UnlockExperimentalVMOptions
    -H:+SharedArenaSupport
    -H:+RemoveSaturatedTypeFlows

    # Production: don't pay for stack-trace formatting on rare paths.
    -H:-ReportExceptionStackTraces

    # Build-time resources (CPU on the build host, not runtime).
    "-J-Xmx${NI_BUILD_JVM_XMX}"
)

# PGO is NOT in the CI build because it requires a live load run.
# To rebuild with PGO locally, see ../docs/tuning.md.
