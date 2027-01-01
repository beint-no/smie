# Smie

Fast Kotlin/Java build tool tracking the latest JDK and Kotlin only (no legacy version support, no Android). Modules declare dependencies in `smie.toml` with no plugins or build scripts.

Bundled libraries (independent—each works alone and loads only when named; released together under Smie's version):

| Library | Purpose |
|---|---|
| [Vev](vev/README.md) | Typed PostgreSQL queries from SQL |
| [Thim](thim/README.md) | HTML templates compiled to Java |
| [Riss](riss/README.md) | API contracts and validation from Spring controllers |
| [Pgway](pgway/README.md) | PostgreSQL migrations |

```toml
[workspace]
vev = "X.Y.Z"
```

## Usage

```sh
smie build              # compile and package
smie check              # build, then run all checks and tests
smie analyze --rank     # bytecode + Kotlin static analysis
smie test core          # test one module
smie run web-app        # run with [dev] settings
smie dist               # container image layers in .smie/dist/<module>/
smie lock               # update smie.lock after dependency changes
smie explain core       # why a module rebuilt
smie compact db         # fold a module's Pgway migrations into one V1
smie outdated           # check newer dependency versions
smie idea               # generate IntelliJ IDEA files (rerun after editing smie.toml)
```

Downloads from [Google's Maven Central mirror](https://maven-central.storage-download.googleapis.com/), falling back to Maven Central. Every command supports `--json`. Pass `--locked` in CI/deploys to fail on a stale `smie.lock`.

## Install

Download a binary + `SHA256SUMS` from the [latest release](https://github.com/beint-no/smie/releases/latest), or run `make install`. Requires the latest JDK (and latest PostgreSQL for Vev/Pgway modules).

## Configuration

```toml
# workspace smie.toml
[workspace]
name = "shop"
group = "com.example"
spring_boot = "X.Y.Z"
modules = ["core", "web-app"]

[dependencies]
slf4j = "org.slf4j:slf4j-api:X.Y.Z"

[defaults]            # applies to all modules
kotlin_args = ["-Werror"]
```

```toml
# web-app/smie.toml
type = "spring-boot"
main = "com.example.AppKt"
deps = [":core", "slf4j"]

[dev]                 # `smie run` and `smie dev-launch` only, never packaged
deps = ["org.springframework.boot:spring-boot-devtools"]
jvm_args = ["-Xmx1g"]
[dev.env]
KEY_FILE = "$ROOT/dev-credentials/key.p12"
KEY_PEM = "@$ROOT/dev-credentials/key.pem"   # file contents
```

Unknown keys are errors. `api_deps`, `compile_only`, `runtime_only`, `test_deps`, and `test_runtime_only` match Gradle semantics. Kotlin defaults to latest (`kotlin` in `[workspace]` overrides it; Kotlin stdlibs follow the compiler).

Optional module overrides:

```toml
annotation_processors = [":processor"]       # module or coordinate ([ksp] and generators too)
test_inputs = ["../fixtures"]                # external files read by tests

[resource_paths]                             # remap files inside the JAR
"../native/dist/macos" = "com/example/natives/macos"

[[test_runs]]                                # isolated JVM test run
name = "without-library"
classes = ".*MissingLibraryTest"
env = { LIBRARY = "/missing" }

[[test_runs]]
name = "smoke"
main = "com.example.SmokeTest"               # main class instead of JUnit
```

- JMH benchmarks: set `main = "org.openjdk.jmh.Main"` + JMH annotation processor; run `smie run benchmarks -- -f 1`.
- Local library overrides: `--override no.beint.vev=../smie/vev` or `[overrides]` in gitignored `smie.local.toml`.

## Publishing libraries

```toml
# workspace smie.toml
[publish]
modules = ["core", "spring"]
name = "Shop"
description = "A shop"
url = "https://github.com/example/shop"
```

Modules may override `name`/`description` and add `licenses`/`source_paths` in their own `[publish]`.

- `smie bundle`: runs checks/tests and packs JARs, sources, Javadoc, and POMs into `.smie/bundle/`.
- `smie publish`: bundles, GPG-signs, and publishes to Maven Central (irreversible; requires clean checkout tagged `v<version>` plus `MAVEN_CENTRAL_USERNAME`, `MAVEN_CENTRAL_PASSWORD`, `SIGNING_KEY`, `SIGNING_KEY_PASSWORD`).
- `smie publish --local`: installs to `~/.m2/repository` for Maven/Gradle consumers.

No Gradle module metadata is published; name platform-specific artifacts directly (e.g. `no.beint.glimt:jpeg-macos-arm64`).

## Container image

`smie dist` splits output into three layers by change frequency—copy in this order:

```dockerfile
COPY .smie/dist/web-app/dependencies/ /app/
COPY .smie/dist/web-app/modules/ /app/
COPY .smie/dist/web-app/application/ /app/
CMD ["java", "-jar", "/app/application.jar"]
```

## How it works

- One shared compiler daemon serves all worktrees and exits when idle.
- `~/.smie/cache` content-addresses all outputs, shared across worktrees via CoW clones (macOS) or hard links (Linux).
- Modules recompile only when own inputs or visible dependency APIs change (inline functions, constants, and enums are visible; function-body edits stop at the module).
- Large modules recompile only affected Kotlin files after the first edit; function-body edits skip Thim/Riss (declaration-only).
- `smie dist` always builds cleanly without incremental shortcuts—run it before `smie check` in deploys so checks reuse its classes.
- Gradle-compatible dependency resolution; `smie.lock` SHA-256-pins every artifact, compiler, and tool.
- Checks use a dedicated PostgreSQL instance in `~/.smie`.

## `smie check` coverage

Vev call graph / unused queries / unused tables; Pgway migrations & schema lint; Thim CSS, icons, messages, and `#id` refs; build conventions; unused module deps; AgentsAPI links; image resources; all JUnit tests. Checks fail if they find nothing to inspect.

## Speed

218 modules / 580k lines of Kotlin on an 18-core Mac (seconds):

| Scenario | Time (s) |
|---|---:|
| Nothing changed | 0.1 |
| `check` (no changes) | 0.2 |
| App rebuilt after a function edit | 0.5–1 |
| The same, first edit in a large module | 6–19 |
| New worktree of cached commit | 0.8 |
| Deploy package after editing largest module | 15 |
| Clean build (no cache) | 44 |
| The same, compiler not running yet | 62 |

## Developing & releasing

`make test` packs and tests Smie with this checkout's libraries. Each library is its own workspace (`make smie && cd vev && ../smie check`).

Library compilers and checks run via `Pool.RunTool` from the library's own artifact; library-specific checks belong in the library, not Smie.

Release with `make version V=<version>`, merge, and push tag `v<version>` (publishes Maven Central libraries, then Smie binaries).

## License

Smie and its libraries use the [ReAI Open Source License](LICENSE).
