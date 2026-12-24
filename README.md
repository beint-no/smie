# Smie

A build tool for Kotlin and Java applications and libraries on JDK 27. It replaces Gradle: Eteo, ReAI, Utin
and our libraries are built with it.

Smie knows our stack (Kotlin, KSP, Vev, Thim, Riss, Pgway, Spring Boot), so an application needs no plugins and no build
logic. Each module has a `smie.toml` with its dependencies and little else.

## Use

```sh
smie import-gradle      # create smie.toml files and list what could not be converted
smie build              # compile and package
smie check              # build, then run every check and every test
smie analyze --rank     # static analysis over compiled bytecode and Kotlin sources (works on Smie and Gradle repos)
smie test core          # tests of one module
smie run web-app        # start an application with its [dev] settings
smie dist               # layers for a container image in .smie/dist/<module>/
smie lock               # update smie.lock after changing dependencies
smie explain core       # why a module was rebuilt
smie compact db         # fold the Pgway migrations of a module into one V1
smie outdated           # newer versions of what smie.toml names
smie idea               # IntelliJ IDEA project files; run it again after changing smie.toml
```

Smie downloads from [Google's mirror](https://maven-central.storage-download.googleapis.com/) of Maven Central, and from Central what the mirror does not have yet.

Every command takes `--json`. Use `--locked` in CI and deployments: it fails when `smie.lock` is out of date.

## Install

Download a binary and `SHA256SUMS` from the [latest release](https://github.com/beint-no/smie/releases/latest), or run
`make install` in a checkout. Smie needs JDK 27, Kotlin 2.5.20-Beta1 or newer, and PostgreSQL 19 for modules that use Vev or Pgway.

## Configuration

```toml
# smie.toml in the workspace
[workspace]
name = "shop"
group = "com.example"
kotlin = "2.5.20-Beta1"
spring_boot = "4.2.1"
modules = ["core", "web-app"]

[dependencies]
slf4j = "org.slf4j:slf4j-api:2.0.17"

[defaults]            # applies to every module
kotlin_args = ["-Werror"]
```

```toml
# web-app/smie.toml
type = "spring-boot"
main = "com.example.AppKt"
deps = [":core", "slf4j"]

[dev]                 # only for `smie run` and `smie dev-launch`, never packaged
deps = ["org.springframework.boot:spring-boot-devtools"]
jvm_args = ["-Xmx1g"]
[dev.env]
KEY_FILE = "$ROOT/dev-credentials/key.p12"
KEY_PEM = "@$ROOT/dev-credentials/key.pem"   # the content of the file
```

Unknown keys are errors. `api_deps`, `compile_only`, `runtime_only`, `test_deps` and `test_runtime_only` work as in Gradle.
Kotlin's own libraries need no version; they follow the compiler.

Modules can also say how they differ from the usual layout:

```toml
annotation_processors = [":processor"]       # a module of this workspace, or a coordinate. [ksp] and generators too
test_inputs = ["../fixtures"]                # files outside the module that its tests read

[resource_paths]                             # put files at another path in the JAR
"../native/dist/macos" = "com/example/natives/macos"

[[test_runs]]                                # tests that need a JVM of their own
name = "without-library"
classes = ".*MissingLibraryTest"
env = { LIBRARY = "/missing" }

[[test_runs]]
name = "smoke"
main = "com.example.SmokeTest"               # a main class instead of JUnit
```

A JMH benchmark is a module with `main = "org.openjdk.jmh.Main"` and JMH's annotation processor. Start it with
`smie run benchmarks -- -f 1`.

To try a local library checkout in an application, use `--override no.beint.vev=../vev`, or an `[overrides]` table in
`smie.local.toml`, which Git should ignore.

## Libraries

```toml
# smie.toml in the workspace
[publish]
modules = ["core", "spring"]
name = "Shop"
description = "A shop"
url = "https://github.com/example/shop"
```

A module overrides `name` and `description`, and adds `licenses` and `source_paths`, in its own `[publish]`.

- `smie bundle` runs every check and test and packs JARs, sources, Javadoc and POMs into `.smie/bundle/`.
- `smie publish` does the same, signs with GnuPG and releases on Maven Central. It needs a clean checkout with the tag
  `v<version>`, and `MAVEN_CENTRAL_USERNAME`, `MAVEN_CENTRAL_PASSWORD`, `SIGNING_KEY` and `SIGNING_KEY_PASSWORD` in the
  environment. A release cannot be taken back.
- `smie publish --local` installs in `~/.m2/repository`, for projects that build with Maven or Gradle.

Smie publishes no Gradle module metadata. A library with one artifact per platform is used by naming the artifact, such as
`no.beint.glimt:jpeg-macos-arm64`.

## Container image

`smie dist` writes three folders that change at different rates. Copy them in this order into one directory:

```dockerfile
COPY .smie/dist/web-app/dependencies/ /app/
COPY .smie/dist/web-app/modules/ /app/
COPY .smie/dist/web-app/application/ /app/
CMD ["java", "-jar", "/app/application.jar"]
```

## How it works

- One compiler process serves every worktree on the machine and stops when idle.
- Outputs are stored once in `~/.smie/cache`, by the hash of everything that went into them. Worktrees share them as
  copy-on-write clones on macOS and as hard links on Linux.
- A module is recompiled only when its own input changes or when something it can see in a dependency changes. Edits
  inside function bodies stop at the module. Inline functions, constants and enums count as visible.
- After the first edit of a large module in a checkout, only the Kotlin files an edit affects are compiled again. An edit
  inside a function body does not run Thim and Riss again, because they only look at declarations.
- `smie dist` uses neither shortcut: what you deploy is always generated and compiled from scratch.
  Run it before `smie check` in a deployment, so that the checks reuse those classes instead of compiling once more.
- Dependency versions are resolved the way Gradle does it, and `smie.lock` pins every file by SHA-256, including the
  compiler and all tools.
- Checks run against a shared PostgreSQL 19 in `~/.smie/pg19`, separate from any database you use.

## What `smie check` covers

Vev call graph, unused queries and unused tables; Pgway migrations and schema lint; Thim CSS, icons, messages and `#id`
references; build conventions; unused module dependencies; AgentsAPI links; image resources; all JUnit tests.

A check that finds nothing to look at fails.

## What Smie does not do

- Android apps.
- Gradle plugins, and tests that start Gradle.

These stay on Gradle. `smie import-gradle` lists what it could not convert.

## Speed

`bench/compare.py` times both tools on two checkouts of the same application.

Seconds on an 18-core Mac in December 2026, with both tools warmed up:

| | ReAI, Gradle | ReAI, Smie | Eteo, Gradle | Eteo, Smie |
|---|---:|---:|---:|---:|
| Start the app after an edit in a function in `web-app` | 9.9 | 3.1 | 1.6 | 0.7 |
| The same in a central module | 3.7 | 0.3 | | |
| Start the app after adding a function to a central module | 14.4 | 11.7 | | |
| Nothing changed | 3.3 | 0.1 | 0.5 | 0.04 |
| `check` with nothing changed | 3.3 | 0.2 | 0.5 | 0.4 |
| A new worktree of a commit built before | 23.4 | 0.9 | | |
| Everything, without a cache | 66 | 41 | 19.6 | 3.2 |
| Package for deployment after an edit in `web-app` | 14.7 | 12.0 | 6.3 | 1.3 |

Gradle packages incrementally compiled classes in the last row. Smie compiles them from scratch, on all cores and while
the symbol processors still run. The first edit of `web-app` in a checkout takes Smie about 12 seconds.

## Work on Smie

`make test` runs the tests. To release, set `Version` in `internal/cli/cli.go`, merge, and push a tag `v<version>`. The
release workflow runs only the tests that need no downloads, so run `make test` first.
