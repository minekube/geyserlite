// New Gradle subproject added to Geyser by build/apply-overlay.sh.
// Depends on Geyser's standalone module and produces libgeyserlite.so via
// GraalVM's native-image --shared.

plugins {
    id("geyser.platform-conventions")
    id("org.graalvm.buildtools.native") version "0.10.3"
}

dependencies {
    api(project(":standalone"))

    // GraalVM SDK provides the @CEntryPoint annotation and the
    // CCharPointer / CTypeConversion C-type helpers GeyserBridge.java
    // imports. The GraalVM native-image image already has
    // these classes on the BUILD classpath (substratevm bundles them),
    // but javac at *compile time* doesn't see them unless we pull them
    // in via Maven. compileOnly is enough — the runtime JDK provides
    // the same classes; we just need the symbols at compile time.
    //
    // The compileOnly SDK pin is separate from the native-image container;
    // only these API symbols are needed to compile the bridge.
    compileOnly("org.graalvm.sdk:graal-sdk:23.1.7")

    // GeyserBridge sets Log4j's StatusLogger level before bootstrap
    // initialization to suppress a known native-image-only ServiceLoader
    // warning. The classes are already present through :standalone at
    // runtime/native-image analysis time; compileOnly only exposes the
    // symbols to javac for this bridge subproject.
    compileOnly("org.apache.logging.log4j:log4j-api:2.20.0")
    compileOnly("org.apache.logging.log4j:log4j-core:2.20.0")
}

// The .so build packages the runtime classpath into a fat jar (useFatJar below).
// That classpath carries signed artifacts — org.bouncycastle via :standalone —
// and merging rewrites the manifest, so the vendored META-INF/*.SF signatures no
// longer match their manifest digests. The JVM then refuses the jar while
// native-image reads it:
//   java.lang.SecurityException: Invalid signature file digest for Manifest main attributes
// Drop the signature files, exactly as the shadow plugin already does for the
// ELF jar (which is why only the shared-library build hits this).
tasks.withType<Jar>().configureEach {
    exclude("META-INF/*.SF", "META-INF/*.RSA", "META-INF/*.DSA", "META-INF/*.EC")
}

graalvmNative {
    // The GraalVM Reachability Metadata Repository ships hand-curated
    // reflect-config / resource-config / serialization-config entries
    // for popular libraries (log4j2, netty, jackson, …). Without it,
    // log4j2 plugin discovery fails at .so init with NoSuchMethodError
    // around ServiceLoader.load(Class, ClassLoader) and pattern
    // converters can't find their newInstance(...) factories.
    // The ELF build picks this up implicitly because its agent-config
    // captured the right reflection metadata from a real run; the .so
    // analysis tree differs and needs the curated repo.
    // Docs: https://graalvm.github.io/native-build-tools/latest/end-to-end-maven-guide.html#metadata-repo
    metadataRepository {
        enabled.set(true)
    }

    binaries {
        named("main") {
            imageName.set("libgeyserlite")
            sharedLibrary.set(true)
            // No mainClass for the shared-lib build — there's no
            // main() to invoke. native-image's analysis root is
            // instead provided by GeyserBridgeFeature (registered via
            // -H:Features below), which calls findClassByName on
            // GeyserBridge during analysis setup; that's what makes
            // its @CEntryPoint methods reachable so geyser_* symbols
            // end up in the .so + libgeyserlite.h.
            mainClass.set("")
            useFatJar.set(true)
            // Notes on what's NOT set here:
            //  --static    incompatible with --shared (set via
            //              sharedLibrary = true above).
            //  --libc=musl static musl libs are built without -fPIC, so
            //              the linker can't fold them into a shared
            //              object. The shared library uses the system
            //              glibc instead — its consumer's libc is
            //              already loaded anyway, so there's no benefit
            //              to bundling our own.
            // -march is architecture-specific; the buildtime arch comes
            // from os.arch at config eval.
            val osArch = System.getProperty("os.arch", "x86_64")
            val march = when (osArch) {
                "amd64", "x86_64" -> "-march=x86-64-v2"
                "aarch64", "arm64" -> "-march=armv8-a"
                else -> "-march=compatibility"
            }
            // Mirror flags.sh's NI_FLAGS_COMMON (the ELF build) — kept
            // here in sync with that file. Anything left out vs the ELF
            // breaks differently: a missing init-at-build-time package
            // surfaces as a runtime ServiceLoader / NoSuchMethod error,
            // a missing IncludeResources entry shows up as Geyser
            // "resource not found" at startup. Both are silent in the
            // build itself — only the actual host load catches them.
            //
            // What's intentionally NOT mirrored from flags.sh:
            //   --static / --libc=musl  incompatible with --shared
            //   GeyserBridgeFeature     shared-lib only (analysis root)
            buildArgs.addAll(
                "-H:ConfigurationFileDirectories=${rootProject.projectDir}/agent-config",
                "-H:Features=com.minekube.geyserlite.bridge.GeyserBridgeFeature",
                // .dat and META-INF/services/ are essential for log4j2:
                // Log4j2Plugins.dat encodes the plugin registry, and the
                // services manifests drive ServiceLoader-based discovery.
                // Without those the .so loads fine but log4j's static
                // init chain trips on UpperLookup / ReusableMessageFactory
                // construction and the whole isolate is poisoned.
                """-H:IncludeResources=^(custom-skulls\.yml|permissions\.yml|.+\.json|.+\.properties|.+\.lang|.+\.dat|META-INF/services/.+|languages/.+|mappings/.+|bedrock/.+|assets/.+|.+\.mcpack|(linux|windows|macos)-[^/]+/native/libdatachannel-java\.(so|dll|dylib))$""",
                "--no-fallback",
                "--enable-url-protocols=https,http",
                "--initialize-at-build-time=" + listOf(
                    "org.apache.logging.log4j",
                    "net.minecrell.terminalconsoleappender",
                    "org.jline",
                    "org.fusesource.jansi",
                    "org.yaml.snakeyaml",
                    "java.awt.Color",
                    "com.sun.jna",
                    "com.minekube.geyserlite.bridge.GeyserBridge",
                ).joinToString(","),
                "--initialize-at-run-time=sun.awt.HeadlessToolkit,sun.awt.SunHints",
                // Mirror of the flags.sh override: netty-codec-http's own native-image
                // metadata (new with Geyser 2808f7d's NetherNet transport) asks for
                // --initialize-at-build-time=io.netty, which puts slf4j Log4jLogger
                // instances from netty's static loggers into the image heap.
                "--initialize-at-run-time=io.netty",
                "--strict-image-heap",
                march,
                "-O2",
                "-R:MaxHeapSize=256m",
                "-H:+UnlockExperimentalVMOptions",
                "-H:+SharedArenaSupport",
                "-H:+RemoveSaturatedTypeFlows",
                "-H:-ReportExceptionStackTraces",
                // Analysis workers. Four workers is what `$(nproc)` produces on
                // GitHub's 4 vCPU runners, and on both architectures it has
                // exhausted the 14g builder heap under the same 16 GiB/RAM
                // ceiling: arm64 here (14.18 GB RSS in a passing run, then a
                // failing one), and the standalone ELF build on amd64 + arm64
                // (runs 49161709682 / rerun, "Terminating due to
                // java.lang.OutOfMemoryError: Java space" 351 s and 228 s into
                // analysis). Two workers is the documented way to bound
                // native-image peak memory and is what build/Dockerfile now uses
                // for the ELF too (ARG NI_PARALLELISM). Do not raise it without
                // a bigger runner.
                "--parallelism=2",
                // Keep this in sync with build/flags.sh. Without an
                // explicit cap, native-image auto-sized the builder heap
                // to ~7.6g on GitHub's arm64 runner and OOMed while
                // compiling the shared library.
                "-J-Xmx14g",
            )
        }
    }
}
