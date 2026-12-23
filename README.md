# smie

**`smie`** (Norwegian: *smithy / forge*) is an extremely fast, daemonless, opinionated, agent-friendly build tool for **Kotlin and JVM** projects.

Built in Go with an ephemeral build-scoped JVM compiler worker, `smie` eliminates Gradle's multi-gigabyte background daemons, `.gradle` lock contention across git worktrees, and slow Groovy/Kotlin DSL configuration phases.

## Why `smie`?

- **Zero Daemon, Zero Lock Contention**: The `smie` CLI is a native binary (~2ms startup). No-op/cached builds never start a JVM at all. Multiple agents can build concurrently in separate git worktrees while safely sharing the content-addressable cache (`~/.smie/cache`).
- **Ephemeral Compiler Worker**: When compilation is needed, `smie` launches a single build-scoped JVM worker (`SmieWorker`) that loads `kotlin-compiler-embeddable` once and compiles dirty modules in parallel, then exits cleanly when the build finishes.
- **Pure-Go JVM ABI Compile Avoidance**: `smie` parses `.class` files in pure Go to hash each module's public/internal JVM ABI (ignoring method bodies and private members). Implementation-only edits do not recompile downstream modules.
- **Declarative `smie.toml` + `smie.lock`**: Strictly isolated projects with zero Turing-complete build scripts. `smie.lock` skips POM parsing and network requests on repeat builds.
- **Agent-First CLI**: `--json` structured output (compiler diagnostics with file/line/col/severity, JUnit failure details), `--affected` (git-diff aware), and `smie graph --json`.

## Benchmark (15-module Kotlin project, macOS arm64, JDK 27, Kotlin 2.5.20-Beta1)

| Scenario | Gradle 9.9.4 | Smie 2.0.0 |
| :--- | :--- | :--- |
| **Cold build (15 modules)** | 3,485 ms (warm daemon) / 5,664 ms (`--no-daemon`) | **709 ms** (4.9x–8.0x faster) |
| **No-op up-to-date build** | 412 ms (warm daemon) | **11 ms** (37x faster) |
| **Impl-only edit (root module)** | 338 ms (warm daemon) | **89 ms** (3.8x faster) |

## Quick Start

```sh
# Initialize a new workspace
smie init --kotlin 2.5.20-Beta1 --jvm 25

# Or import an existing Gradle project
smie import-gradle .

# Build all modules (with structured JSON output for agents)
smie build --json

# Run JUnit 5 tests (cached per module)
smie test

# Build & test only modules affected by git changes
smie test --affected

# Run an application module
smie run app

# Inspect the module dependency graph
smie graph --json
```

## Configuration (`smie.toml`)

Root `smie.toml`:

```toml
[workspace]
name = "my-workspace"
kotlin = "2.5.20-Beta1"
jvm = "25"
modules = ["core", "service", "app"]

[boms]
spring-boot = "org.springframework.boot:spring-boot-dependencies:4.2.1"

[dependencies]
junit-jupiter = "org.junit.jupiter:junit-jupiter:5.12.2"
```

Module `app/smie.toml`:

```toml
type = "app"
main = "example.app.MainKt"
deps = [":service"]
test_deps = ["junit-jupiter"]
```

## Installation

```sh
make install
```
