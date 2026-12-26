# Riss

Riss compiles Spring MVC handlers and DTOs into AgentsAPI catalogs and request validators. Contract errors fail the build. The [MCP module](mcp/README.md) turns a catalog into tools that call the same HTTP endpoints.

See the [AgentsAPI guide](AgentsAPI.md) and [JSON Schema](schema/agentsapi.schema.json). An agent can find a task, read one operation and fetch just the schemas it needs. The application owns authentication and authorization.

Requires the latest JDK. The MVC adapter targets the latest Spring Framework and Spring Boot.

## Use

Riss runs as a KSP processor. [Smie](../README.md) sets it up for a module with

```toml
[workspace]          # in the root smie.toml
riss = "X.Y.Z"  # the version of Smie

[riss]               # in the module's smie.toml
enabled = true
```

With another build tool, add `no.beint.riss:spring` to the module, `no.beint.riss:compiler` as its KSP processor, and pass
the `riss.*` options in [RissOptions.kt](compiler/src/main/kotlin/no/beint/riss/compiler/RissOptions.kt).

Declare document metadata on a dedicated type. That type is the source of truth for
scan packages, paths, and document name. Use source annotations from `no.beint.riss.doc` on controllers and DTOs.

```kotlin
@RissDocument(
    name = "public",
    title = "Example API",
    version = "v1",
    scanPackages = ["no.example.api"],
    paths = ["/api/**"],
    security = ["bearer-token"],
)
@RissSecurityScheme(name = "bearer-token", bearerFormat = "JWT")
@RissServer(url = "https://api.example.com", description = "Production")
@RissGlobalHeader(name = "X-Tenant-Id", type = "integer", format = "int32", scope = "tenant")
class PublicApiDocs
```

Load `SpecSets.required("public").agentsJson()` and pass the bytes to `AgentsApi`. The application chooses the routes and their access policy. See [publishing and discovery](AgentsAPI.md) for reader methods.

- Use `@AgentOperation` for reviewed guidance that cannot be inferred from a signature.
- Use `@ParameterObject` to flatten query parameters, `@Body` for request body documentation and `@RissIgnore` to exclude handlers.
- To generate validators alone, set `catalog = false`.

## Lint

Compilation rejects duplicate inputs within a binding location, unknown or duplicate security schemes and incomplete guidance outcomes.
Naming and shape conventions are opt-in. For example, configure the compiler with

```toml
[riss]
enabled = true
lint_banned_names = { keyword = "query", currency = "currencyCode" }
lint_banned_schema_suffixes = ["Request", "Response"]
lint_enum_pattern = "[a-z0-9]+(_[a-z0-9]+)*"
lint_format_by_suffix = { At = "date-time", Date = "date" }
lint_page_schema_prefix = "ApiPageRes"
lint_baseline = "api-lint-baseline.txt"
```

* `lint_banned_names`: a query parameter or schema property must not use a banned name; the error names the one to use.
* `lint_banned_name_patterns`: the same for names matching a regular expression, such as `is[A-Z].*`; the value is the advice.
* `lint_banned_schema_suffixes`: component schema names must not end in these.
* `lint_enum_pattern`: every enum value must match.
* `lint_format_by_suffix`: a name ending in the suffix must have that format.
* `lint_page_schema_prefix`: an operation taking `page` must also take `pageSize` and return a schema with this prefix.
* `lint_positive_ids`: integer `id` and `*Id` path and query parameters must carry `@Positive` or `@Min(1)`.
* `lint_kebab_paths`: static path segments must be lowercase kebab-case and path variables camelCase.
* `lint_require_summary`: every operation must have a non-blank summary.
* `lint_require_valid_request_body`: every `@RequestBody` parameter of a structured DTO type (or collection of structured DTOs) must carry `@Valid`.
* `lint_require_authorization`: every operation (method or enclosing controller class) must carry an authorization annotation from `lint_authorization_annotations` (default `org.springframework.security.access.prepost.PreAuthorize`, including meta-annotations up to depth 3) unless its path matches `lint_public_paths`.

The baseline lists accepted violations, one key per line; text after ` #` is a comment. A key that no longer
violates a rule also fails the build, so the baseline only shrinks. A failing build writes the keys of the new
violations to `.smie/riss/<module>/lint-violations.txt`.

## Modules

- `model`: shared contract model for AgentsAPI
- `runtime`: `SpecSet` and compile-time annotations
- `compiler`: KSP processor. Emits deterministic compact JSON without runtime dependencies
- `spring`: MVC request validation
- `mcp`: independent, dependency-free MCP compiler, runtime, HTTP and stdio transports
- `example`: Spring Boot application used as the integration test

## Build

`smie check` runs all checks and tests, and `smie bundle` also packs the release.
