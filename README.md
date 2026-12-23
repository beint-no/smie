# smie

**`smie`** (Norwegian: *smithy / forge*) is an extremely fast, strictly isolated, opinionated, agent-friendly build tool for **Kotlin and JDK 27** projects.

Built from first principles in Go with a shared, lock-free, stateless JDK 27 compiler/KSP2/Vev/Pgway worker, `smie` replaces Gradle (and `build-logic/`) end-to-end across multi-module Spring Boot monorepos (`reai`, `utin`, `eteo`) and JPMS/JVM libraries (`skald-pdf`, `glimt`, `pgway`, `riss`, `thim`, `vev`).

## Production Benchmarks (`v1.2.0`, macOS arm64, JDK 27, Kotlin 2.5.20-Beta1, `build-logic/` deleted)

### `reai` (216 modules, 5,001 `.kt` files, 106 Vev SQL, 20 Riss KSP2, 5 Thim KSP2, embedded GraphQL, MCP Catalog, Pgway + SchemaLinter, 102 verification gates)

| Scenario | Gradle 9.9.4 (warm daemon) | Smie `v1.2.0` | Speedup |
| :--- | :--- | :--- | :--- |
| **Cold full rebuild (zero cache)** | 95,809 ms | **57,695 ms – 61,843 ms** (critical-path scheduler) | **1.55×–1.66× faster** |
| **No-op up-to-date `build` (216 modules)** | 5,747 ms | **91–133 ms** | **43×–63× faster** |
| **1-module impl edit (`:no-orgnr`, ABI avoidance)** | 4,838 ms | **272 ms** (`built: 1, cached: 215`) | **17.8× faster** |
| **Layered `smie dist` (Docker/`jlink`-ready, zero `BootJar`)** | ~5,747 ms + Docker `extract` | **186 ms** (cached `spring.components` + parallel CoW) | **30×+ faster** |
| **`smie dev-launch web-app` (for `dev-tools/app.py`)** | ~5–10 s | **119 ms** | **>40× faster** |
| **Full `smie check` (all 102 gates: Vev query/table/call-graph, Pgway SchemaLinter, all 4 Thim checks, conventions, module-deps, AgentsAPI)** | tens of seconds | **1,296 ms** (cold Thim) / **126 ms** (warm cached) | **>100× cached** |

### `utin` (`social-media-and-ads-platform`, 30 modules, 24 verification gates)

| Scenario | Smie `v1.2.0` |
| :--- | :--- |
| **Warm no-op `smie dist`** | **55 ms** |
| **Full `smie check` (24 gates: Vev query/table/call-graph, Pgway + SchemaLinter, all 4 Thim checks, conventions, module-deps, AgentsAPI)** | **183 ms** (cold) / **28 ms** (warm cached) |
| **Live layered `java -jar application.jar`** | Verified Spring Boot 4.2.1 startup on JDK 27 |

### `eteo` (19 modules, 13 Vev SQL, 3 Thim KSP2, 4 Riss KSP2, Quiz YAML→JSON, Pgway + SchemaLinter, 21 verification gates)

| Scenario | Gradle 9.9.4 (warm daemon) | Smie `v1.2.0` | Speedup |
| :--- | :--- | :--- | :--- |
| **Cold full rebuild + package (zero cache)** | 37,035 ms | **5,107 ms** | **7.25× faster** |
| **Warm no-op `smie dist`** | 1,604 ms | **53 ms** | **30× faster** |
| **Full `smie check` (21 gates incl. all 4 Thim checks)** | tens of seconds | **366 ms** cold / **341 ms** warm | — |
| **Live composite `--override no.beint.vev=../vev`** | requires Maven publish | **3,827 ms** (in-place local checkout substitution) | — |

### Verified Library Builds & Publishing
- `skald-pdf` (18 JPMS modules + 77/77 `skald-core` JUnit tests)
- `glimt` (12 JPMS modules, `66 ms`)
- `pgway` (`core`, `spring`, `test-support`)
- `riss` (`model`, `runtime`, `compiler`, `spring`, `mcp`)
- `thim` (`runtime`, `compiler`, `spring`)
- `vev` (`cluster`, `runtime`, `compiler` + 31/31 `runtime` JUnit tests + `smie bundle` Maven Central ZIP)

## First-Principles Architecture

- **JDK 27 Only, Zero Legacy**: Directly uses JDK 27 `java.lang.classfile.ClassFile`, virtual threads, and `UnixDomainSocketAddress`.
- **Portable, Cryptographically Verified `smie.lock` (v2)**: Workspace-wide invariant lockfile with zero machine-local paths (portable across macOS, AX42 Linux, and CI) and SHA-256 verification on download and via `smie doctor --verify-checksums`.
- **Strict `smie.toml` Validation**: Rejects typos and unknown keys immediately via `MetaData.Undecoded()`.
- **Sound Compile ABI vs Sound Test Caching**: Pure-Go `.class` ABI hashing skips downstream recompiles on impl-only edits while catching `const val` and Kotlin `inline fun` (`$i$f$`) changes; `smie test` soundly hashes full transitive runtime dependency cache keys so upstream impl edits always re-run downstream tests.
- **One Shared Stateless Worker + Critical-Path Scheduler + 4-Slot Parallel KSP2 Pool**: One C2-JIT-warmed JVM over `/tmp/smie-<uid>-<hash>.sock` serves all parallel worktrees with auto-reconnect, priority-queue critical-path scheduling, immutable CAS classpath JARs, and 4 parallel isolated KSP2 slots.
- **APFS CoW `clonefile` CAS + Flat Binary `StatCache` + `smie cache gc`**: Zero-copy APFS `clonefile` restores JARs/trees with 0 extra disk bytes across worktrees; flat binary `.smie/statcache.bin` loads 6,000+ file hashes in `< 0.5 ms`; bounded cache eviction via `smie cache gc`.
- **Zero-Extraction Layered `smie dist` & `smie dev-launch`**: Parallel CoW layers (`dependencies/lib`, `modules/lib`, `application/application.jar`) + cached `META-INF/spring.components` ready for Docker `COPY`, `jdeps`, `jlink`, and direct `java -jar application.jar`.
- **100% Built-In Verification & Codegen (Zero `build-logic/`)**: Embedded pure-JDK-27 GraphQL codegen, Vev query/table/8-rule call-graph verification, in-process Pgway replay + full 4-rule `SchemaLinter`, all 4 Thim static-asset checks (`thim-message-usage`, `thim-icon-usage`, `thim-css-usage`, `thim-id-references`), all 12 build conventions, unused module dependency gate (`module-deps`), AgentsAPI link verifier (`agents-api-links`), and image resource checks—all CAS-cached.
- **Composite Local Source Overrides (`smie.local.toml` / `--override`) & Publishing**: Test local edits to `vev`/`thim`/`riss`/`pgway` inside `reai`/`eteo`/`utin` instantly without Maven Central publishing, or ship Maven Central Portal bundles with `smie publish --local` / `smie bundle --sign`.

## Quick Start

```sh
# Import an existing Gradle project (reai, utin, eteo, or libraries)
smie import-gradle .

# Build all modules (structured JSON for agents)
smie build --json

# Build + assemble fast Docker/jlink-ready layered distribution
smie dist

# Prepare instant dev launch files (for dev-tools/app.py)
smie dev-launch web-app

# Run all verification gates (Vev, Pgway + SchemaLinter, conventions, module-deps, AgentsAPI)
smie check

# Run JUnit 5 tests (soundly cached per module)
smie test

# Substitute a local library checkout without publishing to Maven Central
smie build --override no.beint.vev=../vev

# Diagnostics & cache management
smie explain no-orgnr
smie doctor --verify-checksums
smie worker status
smie cache stats
smie cache gc --max-gb 10

# Publish library modules locally or bundle for Maven Central Portal
smie publish --local
smie bundle --sign
```

## Installation

```sh
make install
```
