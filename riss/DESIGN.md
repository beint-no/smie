# Design

Riss checks the HTTP contract at build time. The compiler emits one AgentsAPI 1 catalog. JSON Schema uses the 2020-12 dialect, including type arrays for nullable values.

## Compilation

1. The build tool runs the compiler as a KSP processor on the application sources.
2. The compiler finds `@RestController` mappings, `@RissDocument` metadata, and native Riss annotations used as documentation input.
3. It builds component schemas from Kotlin and Java types, validation constraints, Jackson names, and `@Schema`.
4. Named string and object schemas, global headers, default responses and security schemes are read from Riss annotations.
5. Unknown `$ref`s, `Any`/`Object` as a request or response root, non-String map keys, missing path variables and unreadable `@JsonValue` enums fail compilation. Nested `Any`, `Object`, `JsonNode` and unbound type parameters are emitted as unconstrained JSON Schema. Generic types such as `Page<Invoice>` become distinct component schemas. Sealed types become `oneOf` their visible subclasses.
6. A built-in deterministic writer emits the JSON with sorted object keys next to a generated `SpecSet` and a service-loader registration.

## Runtime

The generated `SpecSet` exposes compiled JSON resources through the service loader.

The JDK-only `AgentsApi` reader prepares the search index and encodes cards, schemas and topics once per catalog. Reads return independent byte arrays. Browsing uses ID order. Keyword search ranks matches and preserves that order for ties. See [AgentsAPI](AgentsAPI.md) for wire semantics and [MCP](mcp/README.md) for tool execution.

The Spring MVC adapter validates requests without registering documentation routes. The compiler uses Kotlin and KSP. The model, runtime, Spring adapter and MCP module use Java.
