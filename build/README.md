# build/

The native artifact pipeline. Anything in this directory affects the
`geyserlite` ELF and the `libgeyserlite.so` shared library — that is, the
products everything else in the repo wraps.

## Files

| File | Role |
|---|---|
| `geyser.version` | Pinned upstream `GeyserMC/Geyser` git ref. **Renovate-tracked.** |
| `graalvm.version` | Pinned `ghcr.io/graalvm/native-image-community` image digest. Renovate-tracked. |
| `Dockerfile` | Multi-stage GraalVM build that produces both the ELF and the `.so`. |
| `apply-overlay.sh` | Clones Geyser at `geyser.version`, copies `overlay/`, then applies intent-based mutations and `patches/`. |
| `flags.sh` | Annotated `native-image` flags for the standalone executable. The shared-library Gradle build mirrors the compatible flags. |
| `overlay/` | Files **added** to upstream Geyser before build (additive — never overwrites). |
| `patches/` | `.patch` files applied to upstream Geyser sources (numbered, applied in order). |
| `agent-config/` | GraalVM tracing-agent reflection metadata captured from a real login. Required for native-image to know what classes Gson/Netty/Floodgate reflect. |

## How it produces two artifacts

The `Dockerfile` runs `native-image` twice on the same Geyser source tree:

1. **Standalone executable** (the `geyserlite` ELF) — Geyser's normal main.
   Drop-in for `Geyser-Standalone.jar`.
2. **Shared library** (`libgeyserlite.so` + `libgeyserlite.h`) — built with
   `--shared` from the same code, exporting the `@CEntryPoint`-annotated
   functions in `overlay/geyserlite-native/.../GeyserBridge.java`.

The executable sources `flags.sh`. The shared-library Gradle build mirrors
the compatible flags and owns shared-only settings such as `--shared`.

## Two native-image builds, one preparation stage

The two artifacts share a `prep` stage (GraalVM image + toolchain, the Geyser
clone at the pinned ref with our overlay and patches, the standalone shadow JAR,
and the completed reflection metadata). `image` and `shared` then each compile
exactly one artifact from it.

That shape is load-bearing for CI, not cosmetic. While `shared` was based on the
`builder` stage that produces the ELF, a cold `push: main` job on arm64 compiled
native-image **twice** — once for the ELF it then threw away, once for the `.so`
— and the job's 30-minute cap cancelled the second build 18 minutes in
(run 49161709682), skipping `publish-manifest`, `smoke` and all four runtime
integration gates. Each target now compiles one artifact, and the shared step
additionally reuses the image build's GHA layer cache scope, so a warm run only
re-runs the `.so` build.

Budget to keep a cold run inside the 45-minute job timeout:

| Runner | Stage | Time |
|---|---|---|
| ubuntu-latest / ubuntu-24.04-arm (4 vCPU, 16 GiB) | Geyser clone + overlay + shadow JAR | ~3 min |
| same | one native-image artifact | 6–12 min |

Keep `--parallelism` at 2 for both artifacts, and keep `-J-Xmx` at **11g**.
Both failures that bracket that number were measured on the runner itself:

- `-J-Xmx14g` (13.36 GB, 79.9 % of the runner) is more than the runner can
  back. Cold `push: main` builds died with `java.lang.OutOfMemoryError: Java
  heap space` partway through analysis, on both architectures, with 4 *and* 2
  workers (runs 49161709682, 49169013172) — the kernel could not commit the
  expansion, while the same tree succeeded on other attempts.
- `-J-Xmx8g` (7.64 GB, 45.7 %) is less than the analysis wants. Every cold arm64
  attempt died at 71 s and 161 s, retry included (run 49172862790). Healthy
  builds report 4.52 GB (arm64 executable) and 5.62 GB (arm64 shared library) of
  analysis, so demand sits above 7.64 GB and below 13.36 GB.

11g (11.8 GB, 70.6 %) is the band between them: the builder's non-heap
allocations, the gcc children during linking and the runner's ~2.4 GB of other
residents still fit under `MemAvailable` (14.4 GiB). Do not raise it past ~70 %
of the runner's RAM.

The cap alone is not sufficient. With *identical* inputs — the prep stage reports
the same `197 generated classes, 6 added, 209 updated` on every run — the
analysis alternates between ~4.5 GB and ~8.4 GB of **live** data. On the second
path the Serial GC loops in full collections that reclaim nothing
(`GC(233) Pause Full (Allocation Failure) 8352M->8352M(9244M)` every 3 s for
100 s, run 49178017957) and the build dies at any cap: 8g, 11g and 14g were all
measured. The runner's overcommit policy is not the cause either —
`vm.overcommit_memory=0` on both runner families, so the `CommitLimit` below RAM
is advisory.

The worker count is not the discriminator either: 4, 2 and 1 worker all produced
the same death (runs 49161709682, 49172862790, 49179987059), and serialising the
analysis only doubled the build time. What the failing runs do show is the
collector giving up *below* the cap: `8524–8536 M` of heap against a `10752 M`
limit with `7970 M` live, then full collections every 3 s that reclaimed
nothing. That is the ceiling to design around — the builder does not get the
memory `-Xmx` promises. Switching the build JVM to G1 was tried and is not
possible: native-image's launcher pins Serial GC for the builder and refuses to
start with two collectors selected, so the cap is only a cap on what the
collector can use.

`go/native_image_budget_test.go` pins the worker count and the heap band, and the
`Runner memory` workflow step records `MemAvailable` / `CommitLimit` /
`vm.overcommit_*` before each build so the next failure is attributable instead
of theoretical. `build/native-image-build.sh` keeps the GC curve in the log
(`-J-Xlog:gc`) and retries the executable build once, with a `::warning`, so a
transient failure is visible rather than silent.

## Soft-fork pattern

We don't fork `GeyserMC/Geyser`. We clone the upstream repo at the pinned
ref, then apply our changes as an overlay + minimal patches. See the
"Soft-fork & sync strategy" section in [`../ROADMAP.md`](../ROADMAP.md).

## Updating Geyser

Renovate handles this automatically: it watches `GeyserMC/Geyser` master
and opens a PR bumping `geyser.version`. CI re-applies overlay + patches.
Clean? Auto-merged. Conflict? PR stays open for human attention.

To do it manually:

```sh
echo <new-sha> > build/geyser.version
./build/apply-overlay.sh   # smoke-test locally
git commit -am "chore: bump geyser.version"
git push                    # CI takes over
```

## Refreshing reflection metadata

GraalVM's static analyzer can't see reflective access. We ship a captured
`agent-config/` so the binary works without a live agent run. Refresh when
Geyser changes its reflection surface (rare — major Bedrock protocol bumps
mostly):

```sh
cd /tmp
git clone --recurse-submodules https://github.com/GeyserMC/Geyser.git
cd Geyser && ./gradlew :standalone:shadowJar
# Run with the GraalVM tracing agent attached:
$GRAALVM_HOME/bin/java \
  -agentlib:native-image-agent=config-merge-dir=$GEYSERLITE/build/agent-config \
  -jar bootstrap/standalone/build/libs/Geyser-Standalone.jar --nogui
# In another terminal: connect from a Bedrock client; play 30s; disconnect.
# Stop the JVM with SIGTERM (so the agent flushes).
# Then commit the updated agent-config/.
```

## Why AWT cannot be enabled

The shipped binaries have no AWT. GeyserLite therefore patches the default
player-skin and downloaded Java-skin paths to decode PNGs with the pure-Java
PNGJ library; those paths no longer call `ImageIO`. Other Geyser features that
still use AWT remain unavailable. **Bundling `libawt*.so` does not fix this for
the artifact we actually ship.** Measured
against the pinned `graalvm.version` (`native-image-community:25-ol9`,
JDK 25.0.2) so nobody re-runs the experiment:

1. **native-image never links AWT statically.** It classifies
   `libawt.so`, `libawt_headless.so`, `libawt_xawt.so`, `libjavajpeg.so`,
   `liblcms.so`, and `libfontmanager.so` as `jdk_library` build artifacts and
   writes them *next to* the image, to be loaded at run time via
   `NativeLibraries.loadLibraryRelative`. The image ships
   `lib/static/linux-*/{glibc,musl}/libawt.a`, but nothing links it and
   `native-image --expert-options-all` exposes no option to force it.
   `-H:+StaticExecutableWithDynamicLibC` does not change the classification.

2. **The former amd64 build used `--static --libc=musl`.** Under
   those flags native-image emits *no* AWT libraries at all, and the ELF has
   no dynamic section (`readelf -d` → `There is no dynamic section in this
   file`). It therefore cannot `dlopen` anything: copying the JDK's
   `libawt.so` next to the binary changes nothing. Verified directly.

3. **On a dynamic glibc link, bundling does work.** An arm64 probe running
   `ProvidedSkins`' exact path — `ImageIO.read` followed by
   `SkinProvider.bufferedImageToImageData`'s `getRGB` sweep — decodes 64x64
   RGBA PNGs 9/9 where the unbundled image fails 9/9. (Representative PNGs,
   not the real Mojang skin assets.) It needs the sibling `.so` files present
   *next to the executable*, plus one JNI registration `agent-config/` lacks
   (`java.awt.image.SinglePixelPackedSampleModel`: `bitMasks`, `bitOffsets`,
   `bitSizes`, `maxBitSize`). Headless is auto-detected in a container; no
   `-Djava.awt.headless=true` was required.

Both Linux architectures now use dynamic glibc for NetherNet's libdatachannel
JNI library. This removes the historical static-link restriction in point 2;
it does not bundle AWT's sibling libraries or supply their JNI registrations.

Point 3 is not shippable on its own. Releases publish **bare single-file
binaries** (`geyserlite-linux-<arch>`), and the Go/Rust auto-download path
resolves one file against `checksums.txt`; sibling `.so` files have nowhere
to ride along. Taking it would also mean skins working on arm64 and not on
amd64 unless all target architectures were verified.

General AWT support would still require one of the following; these are not
small, self-contained build-only changes:

- **Upstream GraalVM**: static AWT linking, or AWT support under `--static`.
- **Ship a multi-file artifact** containing the required JDK sibling libraries
  and their JNI registrations. The dynamic libc requirement is already in
  place for NetherNet, but the single-file download contract still needs work.
- **Replace each remaining AWT path** with a native-compatible implementation,
  as the player-skin patch does for PNG decoding. This must be handled per
  feature because AWT is used for more than image decoding.

Do not spend time on `-Djava.awt.headless=true` or on copying `libawt*.so`
into the runtime stage: the release download path does not distribute them.

## NetherNet native acceptance

The executable, Windows build and shared-library build retain upstream
`libdatachannel-java` native resources. Linux executables use dynamic glibc
because static musl executables cannot load JNI libraries at runtime.
`agent-config/jni-config.json` contains the libdatachannel JNI
entries selected from a GraalVM 25 tracing-agent run of Geyser `036293d`,
libdatachannel `0.24.6.0-20261020.080217-6`, Linux arm64, with both transports
and built-in signaling enabled. Its JNI loader eagerly resolves the callback
methods when loading the library, including callbacks not used during startup.
The minimal container already supplies OpenSSL3; its runtime stage also copies
libgcc_s and zlib from Debian. Without libgcc_s, libdatachannel cannot load even
though its JNI resource is present. Verify all DT_NEEDED entries, not only the
executable's direct dependencies, when changing the runtime base.

The selected entries are converted to the legacy JNI metadata schema so both
the Linux GraalVM25 and Windows GraalVM21 builds use the same registrations.
The three `Identity` record types in `reflect-config.json` come from a second
agent run that completed a signed protocol2225 WebRTC round trip, not startup
alone. Their canonical constructors/accessors and record fields are needed by
Gson to parse the SDP identity assertion; omitting them turns valid signed
offers into native-only HTTP401 responses.

The native-image CI smoke uses `nethernet-smoke/config.yml` in an isolated
container. The separate Go module performs HTTP discovery, signed SDP/ICE/
DTLS/SCTP negotiation and a Bedrock NetworkSettings round trip over WebRTC;
the existing RakNet probe runs against the same process. The fixture disables
Xbox identity validation only for this synthetic connection and must never
be used as a production configuration. Production joins still need a real
authenticated client, and this test does not claim support for an unreleased
Bedrock packet codec.

CI maps `fly-global-services` to loopback alias `127.0.0.2` and uses the host
network. TCP discovery targets `127.0.0.1`, while both UDP transports bind
the alias. Without the environment override, discovery cannot reach that
different bind; this also exercises the embedded-accessible override path.

On Fly, keep the UDP bind on `fly-global-services`, and set
`GEYSERLITE_SIGNALING_ADDRESS=0.0.0.0` for the TCP signaling listener. This works
for both embedding APIs and subprocess mode. The subprocess system property
`-DgeyserSignalingAddress` takes precedence over that environment setting.
For `transport: both`, expose TCP 19132, keep RakNet UDP 19132, and expose
WebRTC UDP 19133 without port rewriting. Advertise the app's dedicated IPv4
address with `bedrock.signaling.advertise-addresses`; Fly's egress/STUN address
is not the public service address.

## Geyser 26.70 pin

`build/geyser.version` pins upstream commit `e2dc75b5b7` ("API 2.12.2: 26.70
Support, new API for custom blocks"), the upstream master tip that registers
`Bedrock_v2259` as Bedrock `26.70`, so the supported Bedrock ceiling is now
protocol 2259. The previous pin (`d515a97e3d`) was the tip of the 26.60 series;
the 26.70 series also takes in three upstream commits it deliberately excluded,
and each one has a consumer consequence:

- `5a617feac8` restructures Bedrock packet and login handling
  (`UpstreamPacketHandler`, `LoggingPacketHandler`, `LoginEncryptionUtils`,
  `SkinProvider`, `GeyserSession`, `WorldManager`). Patches `0002`, `0003`,
  `0004`, `0005`, `0006`, `0007` and `0009` are retargeted onto that structure
  in this change; their intent is unchanged.
- `014d8bb529` and `64bb3993b4` make NetherNet the default transport and
  **remove the RakNet-only transport**. `Transport` is now
  `NETHERNET|BOTH`; `transport: raknet` is migrated to `nethernet` wherever it
  is set (config file at any version, overrides, CLI) with an operator
  warning. RakNet players are served only with `transport: both`, which needs
  signaling (TCP), the WebRTC UDP port and advertised signaling addresses
  alongside the RakNet UDP port. Consumers that do not set `transport`
  explicitly therefore become NetherNet-only. moxy's prod `configOverrides`
  already pin `transport: both`, `webrtc-port: 19133` and
  `signaling.advertise-addresses`, and `connect-proxy`'s `bedrock` process
  group exposes UDP 19132 (RakNet), TCP 19132 (signaling, TLS) and UDP 19133
  (WebRTC), so the Connect edge keeps serving RakNet on this pin.
- `64bb3993b4` also removes `advanced.bedrock.use-haproxy-protocol` (inbound
  Bedrock proxies are listed in `advanced.bedrock.haproxy-protocol-whitelisted-ips`
  instead). `advanced.java.use-haproxy-protocol` — what a consumer sets to
  speak PROXY protocol to its Java backend, and what moxy sets for the
  127.0.0.1 Gate hop — still exists with unchanged behaviour.

The 26.70 block palette is upstream source: `BlockRegistryPopulator` registers
`26_40`, `26_50`, `26_60` and `26_70` against distinct codecs, and the
`ICanHasMoreStates` remapper chain is unchanged. Upstream still drops Bedrock
26.30 (`Bedrock_v1001`), so the supported Bedrock range becomes 26.40 – 26.70;
`build/validate-geyser-source.py` validates the four palette registrations and
rejects a codec registered for two palettes.

A merged pin is not a deployed edge. The ceiling only moves once a geyserlite
release carries this pin into the consumer image and that image is rolled out,
and the closing evidence is the edge's own RakNet MOTD advertising protocol
2259 plus a real 26.70 client join.

## Native smoke predicate and the log4j status noise

Two traps on this pin, both recorded here because they cost a red `build-windows`
run and a wrong diagnosis:

- **The smoke must not assert a default transport.** Up to 26.60 the Windows
  smoke waited for `Started Geyser on UDP port` from a default config, which
  worked because `transport: raknet` was the default and RakNet logged that line.
  26.70 defaults to `transport: nethernet` and removed RakNet-only, so the same
  `.exe` starts normally, logs `Built-in signaling started on ...`, and never
  prints the RakNet line. The 26.70 job was red on the predicate, not on startup:
  the process stayed alive and completed its startup banner (`Done (5.355s)!`).
  The Windows lane now runs `nethernet-smoke/config-windows.yml` (`transport:
  both`), requires `Started Geyser on` (RakNet bound) *and* `Built-in
  signaling started on` (NetherNet up), and then completes a synthetic RakNet
  handshake with `go/cmd/bedrock-probe` against the shipped `.exe`. When the
  transport default changes upstream again, update the fixture — not the
  assertions — and keep those two lines plus the MOTD probe as the successes.
  The Windows lane also runs the NetherNet (WebRTC) join from
  `build/nethernet-smoke` (`GEYSERLITE_NETHERNET_SMOKE_ADDRESS=http://127.0.0.1:19132`)
  as a gating step, because that is the only path that loads the
  Windows-native `libdatachannel` `.dll`, and a broken JNI registration there
  (26.70's `SctpStats.create` signature) never shows up in a startup line — only
  a live transport reaches it. Getting the join green on Windows is a fixture
  question, not an artifact one: NetherNet's ICE binds `bedrock.address`, and
  go-nethernet/pion gathers no loopback candidate of its own, so a loopback bind
  leaves no usable candidate pair — `start ICE: context deadline exceeded`,
  which is what the first attempt hit on `f792111`. `config-windows.yml`
  therefore binds `0.0.0.0` and omits `signaling.advertise-addresses`, so the
  signaling answer carries every candidate ICE gathered on the runner's own
  interfaces; that is also upstream's recommended operator shape. No
  `New-NetFirewallRule` is added for UDP 19133: both ICE agents run on the
  runner and address the runner's own addresses, which the Windows Filtering
  Platform classifies as loopback (`FWP_CONDITION_FLAG_IS_LOOPBACK`), so the
  profile's inbound block rules never see the flow — and a rule scoped to this
  step would mask exactly the failure class the join exists to catch. That is
  also the empirical answer on a hosted runner: the gating join completes in
  ~0.3 s with the image's default inbound rules (first green gate: run
  `49129675512` on `51d9f60`). If a future runner image does start filtering
  it, the step prints the runner's IPv4 addresses next to the GEYSER logs before
  failing, and the fix is a step-scoped allow rule for the executable on UDP
  19133 — not dropping the join.
- **`InternalError: Defining hidden classes at runtime is not supported` from
  `io.netty.util.ResourceLeakDetector.<clinit>` is log4j StatusLogger noise, not
  a startup failure.** `main`'s first statement is netty's leak-detector
  class-init, which creates netty's slf4j logger, which starts the log4j
  `LoggerContext`, whose `WatchManager` loads `WatchEventService` through a
  runtime lambda that native-image cannot define. log4j catches it and reports it
  twice (DefaultConfiguration fallback, then `log4j2.xml`) before Geyser's own
  logging exists. It happens on 26.60 and on Linux images too (GraalVM 21 and 25
  alike), and the standalone bootstrap is byte-identical between the two pins.
  `build/apply-overlay.sh` therefore silences `StatusLogger` as the very first
  statement of `main`; the previous placement (just before
  `GeyserStandaloneLogger.setupStreams`) was one line too late and let both
  dumps print on every start.

## Local build (for development)

Requires Docker. `make build` (or directly):

```sh
docker build -f build/Dockerfile -t geyserlite-build .
```

Outputs are extracted from the build container; see the Dockerfile for
the exact tags.
