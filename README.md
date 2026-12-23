# smie

**`smie`** (Norwegian: *smithy / forge*) is an extremely fast, strictly isolated, opinionated, agent-friendly build tool for **Kotlin and JDK 27** projects.

Built from first principles in Go with a shared, lock-free, stateless JDK 27 compiler/KSP2/Vev worker, `smie` replaces Gradle end-to-end across multi-module Spring Boot monorepos (`reai`, `eteo`) and JPMS/JVM libraries (`skald-pdf`, `glimt`, `pgway`, `riss`, `thim`, `vev`).

## Production Benchmarks (macOS arm64, JDK 27, Kotlin 2.5.20-Beta1)

### `reai` (216 modules, 5,001 `.kt` files, 106 Vev SQL, 20 Riss KSP2, 5 Thim KSP2, Shopify GraphQL, MCP Catalog, Pgway, Build Conventions)

| Scenario | Gradle 9.9.4 (warm daemon) | Smie `v1.0.0` | Speedup |
| :--- | :--- | :--- | :--- |
| **Cold full rebuild + package (zero cache)** | 95,809 ms (`bootJar`) | **57,695 ms** (warm worker) / **71,549 ms** (cold worker `dist`) | **1.66× faster** |
| **No-op up-to-date build (216 modules)** | 5,747 ms | **91 ms** | **63× faster** |
| **1-module impl edit (`:no-orgnr`, ABI avoidance)** | 4,838 ms | **299 ms** (`built: 1, cached: 215`) | **16.2× faster** |
| **Layered `smie dist` (Docker/`jlink`-ready, zero `BootJar`)** | ~5,747 ms + Docker `extract` | **306 ms** (3.4× faster than `BootJar`) | **18×+ faster** |
| **Fresh 2nd agent worktree (all 216 modules)** | ~15–95 s + new 4 GB daemon | **811 ms** (`build`) / **306 ms** (`dist`), 0 extra RAM/disk | **20×–60× faster** |
| **Full `smie check` (95 gates: 93 Vev + tables + Pgway + conventions)** | seconds | **402 ms** (cached Pgway) / **1,384 ms** (cold Pgway) | — |

### `eteo` (19 modules, 13 Vev SQL, 3 Thim KSP2, 4 Riss KSP2, Quiz YAML→JSON, Pgway)

| Scenario | Gradle 9.9.4 (warm daemon) | Smie `v1.0.0` | Speedup |
| :--- | :--- | :--- | :--- |
| **Cold full rebuild + package (zero cache)** | 37,035 ms | **5,107 ms** | **7.25× faster** |
| **No-op up-to-date build (19 modules)** | 1,604 ms | **35 ms** | **45× faster** |
| **1-module impl edit (`:hashing`)** | 653 ms | **93 ms** (`build`) | **7.0× faster** |
| **Full `smie check` (16 gates: Vev + tables + Pgway + image resources)** | seconds | **332 ms** (cached Pgway) / **564 ms** (cold Pgway) | — |

### Verified Library Builds
- `skald-pdf` (18 JPMS modules + 77/77 `skald-core` JUnit tests passing)
- `glimt` (12 JPMS modules, `66 ms`)
- `pgway` (`core`, `spring`, `test-support`)
- `riss` (`model`, `runtime`, `compiler`, `spring`, `mcp`)
- `thim` (`runtime`, `compiler`, `spring`)
- `vev` (`cluster`, `runtime`, `compiler` + 31/31 `runtime` JUnit tests passing)

## First-Principles Architecture

- **JDK 27 Only, Zero Legacy**: Directly uses JDK 27 `java.lang.classfile.ClassFile`, virtual threads, and `UnixDomainSocketAddress`.
- **Immutable Content-Addressed Classpath**: Passes immutable `~/.smie/cache/<key>/output.jar` paths on `-classpath` to `K2JVMCompiler`, `javac`, and `KSP2`, eliminating stale-JAR bugs in `FastJarFileSystem` and sharing mmap caches across all parallel agent worktrees.
- **Sound Pure-Go JVM + Kotlin ABI Compile Avoidance**: Parses `.class` constant pool, non-private members, `Signature`, `ConstantValue` (`const val`), `kotlin.Metadata`, and detects Kotlin `inline` functions (`$i$f$` in `LocalVariableTable`) so normal edits skip downstream modules while `const val` and `inline fun` edits soundly invalidate callers.
- **One Shared Stateless Worker + 4-Slot Parallel KSP2 Pool**: One workspace-agnostic C2-JIT-warmed JVM over `/tmp/smie-<uid>-<hash>.sock` serves all parallel worktrees (max 4 GB total vs 40 GB for 10 Gradle daemons), running Kotlin/Java compilation across all CPU cores and up to 4 isolated KSP2 `URLClassLoader` slots in parallel.
- **APFS CoW `clonefile` CAS + Flat Binary `StatCache`**: Zero-copy APFS `clonefile` restores cached JARs/trees with 0 extra disk bytes across worktrees; flat binary `.smie/statcache.bin` loads 6,000+ file hashes in `< 0.5 ms`.
- **Persistent Content-Addressed PostgreSQL 19 Cluster (`~/.smie/pg19/`)**: One shared Postgres 19 server across builds and worktrees with databases keyed by `vev_<sha256(pgVer + migrations)>`, plus CAS caching of Vev and Pgway outputs.
- **Zero-Extraction Layered `smie dist` (and optional `smie boot-jar`)**: Emits `dependencies/lib/`, `modules/lib/`, and a thin `application/application.jar` with standard `MANIFEST.MF` `Class-Path` + `META-INF/spring.components`—eliminating `BootJar` pack-then-unpack in Dockerfiles, launching directly via `java -jar application.jar` with zero `JarLauncher` overhead, and staying 100% compatible with `jdeps`, `jlink`, and `-Xshare:dump` / AOT cache.
- **Built-In Fast Verification (`smie check`)**: Parallel Vev query/table usage, Pgway offline + live Postgres 19 idempotency verification, JDK 27 Class-File + Go build conventions (SecurityFilterChain `@Order`, controller authorization, `@Value`, SLF4J/Optional/BOM/`@Transactional` hygiene), and image resource checks.

## Quick Start

```sh
# Import any existing Gradle Kotlin DSL project (reai, eteo, or libraries)
smie import-gradle .

# Build all modules (structured JSON for agents)
smie build --json

# Build + assemble fast Docker/jlink-ready layered distribution (~300ms)
smie dist

# Or package a single-file Spring Boot executable BootJar
smie boot-jar

# Run all build-time verification gates (Vev, Pgway, conventions, image resources)
smie check

# Run JUnit 5 tests (cached per module)
smie test

# Build/test only modules affected by git diff
smie build --affected
smie test --affected
```

## Installation

```sh
make install
```
