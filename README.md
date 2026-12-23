# smie

**`smie`** (Norwegian: *smithy / forge*) is an extremely fast, strictly isolated, opinionated, agent-friendly build tool for **Kotlin and JDK 27** projects.

Built from first principles in Go with a shared, lock-free, stateless JDK 27 compiler/KSP2/Vev worker, `smie` replaces Gradle end-to-end across multi-module Spring Boot monorepos (`reai`, `eteo`) and JPMS/JVM libraries (`skald-pdf`, `glimt`, `pgway`, `riss`, `thim`, `vev`).

## Production Benchmarks (macOS arm64, JDK 27, Kotlin 2.5.20-Beta1)

### `reai` (216 modules, 5,001 `.kt` files, 106 Vev SQL modules, 20 Riss KSP2, 5 Thim KSP2, Shopify GraphQL, MCP Catalog, Spring Boot 4.2.1 `BootJar`)

| Scenario | Gradle 9.9.4 (warm daemon) | Smie 1.0.0 | Speedup |
| :--- | :--- | :--- | :--- |
| **Cold full rebuild + `bootJar` (no cache)** | 95,809 ms | **57,695 ms** (warm worker) / **79,401 ms** (cold worker) | **1.66× faster** |
| **No-op up-to-date build (216 modules)** | 5,747 ms | **98–199 ms** | **29×–58× faster** |
| **1-module impl edit (`:no-orgnr`, ABI avoidance)** | 4,838 ms | **299 ms** | **16.2× faster** |
| **Fresh 2nd agent worktree (`build` / `boot-jar`)** | ~15–95 s + new 4 GB daemon | **811 ms** (`build`) / **719 ms** (`boot-jar`), 0 extra RAM/disk | **20×–60× faster** |
| **Full `smie check` (93 Vev query + table usage)** | seconds | **274 ms** | — |

### `eteo` (19 modules, 13 Vev SQL modules, 3 Thim KSP2, 4 Riss KSP2, Quiz YAML→JSON, Spring Boot 4.2.1 `BootJar`)

| Scenario | Gradle 9.9.4 (warm daemon) | Smie 1.0.0 | Speedup |
| :--- | :--- | :--- | :--- |
| **Cold full rebuild + `bootJar` (no cache)** | 37,035 ms | **5,107 ms** | **7.25× faster** |
| **No-op up-to-date build (19 modules)** | 1,604 ms | **39 ms** | **41× faster** |
| **1-module impl edit (`:hashing`)** | 653 ms (`bootJar`) | **93 ms** (`build`) / **655 ms** (`boot-jar`) | **7.0× faster (`build`)** |
| **Fresh 2nd agent worktree (`boot-jar`)** | ~15–37 s + new 2 GB daemon | **995 ms** | **15×–37× faster** |

### Verified Library Builds
- `skald-pdf` (18 JPMS modules + 77 `skald-core` JUnit tests passing)
- `glimt` (12 JPMS modules)
- `pgway` (`core`, `spring`, `test-support`)
- `riss` (`model`, `runtime`, `compiler`, `spring`, `mcp`)
- `thim` (`runtime`, `compiler`, `spring`)
- `vev` (`cluster`, `runtime`, `compiler` + 31 `runtime` JUnit tests passing)

## First-Principles Architecture

- **JDK 27 Only, Zero Legacy**: Uses JDK 27's `java.lang.classfile.ClassFile` API, virtual threads, and `UnixDomainSocketAddress` directly—no compatibility branches for older JDKs.
- **One Shared Stateless Worker Across All Worktrees**: Instead of Gradle spawning a 4 GB stateful daemon per git worktree (40 GB for 10 parallel agents + `.gradle` lock contention), `smie` runs **one** workspace-agnostic compiler/KSP2/Vev worker over `/tmp/smie-<uid>-<hash>.sock` (15-min idle timeout, `--no-daemon` fallback).
- **APFS CoW `clonefile` CAS + Fast Stat Cache**: All compiled JARs, Vev SQL outputs, KSP2 outputs, generator outputs, and test passes are stored in `~/.smie/cache` and restored via zero-copy APFS `clonefile` (hardlinks on Linux). A `(mtime_ns, size)` stat cache hashes 5,000+ Kotlin files in milliseconds.
- **Persistent Content-Addressed PostgreSQL 19 Cluster (`~/.smie/pg19/`)**: Instead of Gradle's `VevCluster` spinning up and migrating a disposable Postgres 19 server on every build, `smie` maintains one shared local Postgres 19 cluster with content-addressed databases (`vev_<sha256(pgVer + migrations)>`), plus APFS CAS caching of Vev outputs.
- **In-Process Warm KSP2 Engine**: Runs `no.beint.thim:compiler` and `no.beint.riss:compiler` directly via `KSPJvmConfig.Builder` + `KotlinSymbolProcessing.execute()` inside the warm worker JVM—with JDK 27 Class-File route extraction (`thim_routes`).
- **Pure-Go Spring Boot 4.x `BootJar` & `spring.components`**: Generates `META-INF/spring.components` across all workspace JARs in ~15 ms via JDK 27 Class-File API and packages runnable Spring Boot 4.x executable fat JARs + `dev-launch` files in pure Go.
- **Pure-Go JVM ABI Compile Avoidance**: Parses `.class` files (constant pool, public/internal members, `Signature`, `ConstantValue`, `kotlin.Metadata`) so implementation-only edits never recompile downstream modules.
- **Agent-First CLI**: `--json` structured diagnostics & test failures, `--affected` (git-diff aware), `smie graph --json`, and flexible flag ordering.

## Quick Start

```sh
# Import any existing Gradle Kotlin DSL project (reai, eteo, or libraries)
smie import-gradle .

# Build all modules (structured JSON for agents)
smie build --json

# Build + package Spring Boot executable BootJar(s) + dev-launch files
smie boot-jar

# Run build-time checks (Vev query/table usage, image resources, custom checks)
smie check

# Run JUnit 5 tests (cached per module)
smie test

# Build/test only modules affected by git diff
smie build --affected
smie test --affected

# Manage shared background helpers
smie worker stop
smie pg stop
```

## Installation

```sh
make install
```
