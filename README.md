# Smie

A fast build tool for Kotlin and Java applications and libraries. It follows the latest JDK and Kotlin and supports no
older versions.

Smie knows our stack, so an application needs no plugins and no build logic. Each module has a `smie.toml` with its dependencies and little else.

This repository also has the libraries whose code is generated or checked during the build:

| | |
|---|---|
| [Vev](vev/README.md) | typed PostgreSQL queries from SQL files |
| [Thim](thim/README.md) | HTML templates compiled to Java |
| [Riss](riss/README.md) | API contracts and request validation from Spring controllers |
| [Pgway](pgway/README.md) | PostgreSQL migrations |

Each one works without the others, and Smie loads only those a workspace names. They are released together, under the
version of Smie:

```toml
[workspace]
vev = "X.Y.Z"
```

## Use

```sh
smie build              # compile and package
smie check              # build, then run every check and every test
smie analyze --rank     # static analysis over compiled bytecode and Kotlin sources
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
`make install` in a checkout. Smie needs the latest JDK, and the latest PostgreSQL for modules that use Vev or Pgway.

## Configuration

```toml
# smie.toml in the workspace
[workspace]
name = "shop"
group = "com.example"
spring_boot = "X.Y.Z"
modules = ["core", "web-app"]

[dependencies]
slf4j = "org.slf4j:slf4j-api:X.Y.Z"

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

Unknown keys are errors. `api_deps`, `compile_only`, `runtime_only`, `test_deps` and `test_runtime_only` work like the
configurations of the same names in Gradle.
Smie brings the latest Kotlin; `kotlin` in `[workspace]` picks another version. Kotlin's own libraries follow the compiler.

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

To try a local library checkout in an application, use `--override no.beint.vev=../smie/vev`, or an `[overrides]` table in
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
- Checks run against a shared PostgreSQL in `~/.smie`, separate from any database you use.

## What `smie check` covers

Vev call graph, unused queries and unused tables; Pgway migrations and schema lint; Thim CSS, icons, messages and `#id`
references; build conventions; unused module dependencies; AgentsAPI links; image resources; all JUnit tests.

A check that finds nothing to look at fails.

Smie does not build Android apps.

## Speed

Seconds for an application with 216 modules and 130,000 lines of Kotlin, on an 18-core Mac:

| | |
|---|---:|
| Nothing changed | 0.1 |
| `check` with nothing changed | 0.2 |
| Start the app after an edit in a function | 0.3 to 3.1 |
| A new worktree of a commit built before | 0.9 |
| Package for deployment after an edit in the largest module | 12 |
| Everything, without a cache | 41 |

## Work on Smie

`make test` runs Smie's own tests, which pack the libraries of this checkout and use them. Each library is a workspace of its
own: `make smie && cd vev && ../smie check`.

Smie runs a library's compiler and checks as a main class from the library's own artifact and passes everything as arguments
(`Pool.RunTool`). A failed check throws, and the message is what the developer sees. A check of a library belongs in the
library, not in Smie.

To release, run `make version V=<version>`, merge, and push the tag `v<version>`. The release workflow publishes the libraries
on Maven Central and then Smie's binaries.

## License

Apache 2.0, also for the libraries. See [LICENSE](LICENSE).
