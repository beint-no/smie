# Performance and verification

The suite measures three separate costs: migrating a fresh build database, describing
and generating SQL contracts, and compiling generated Kotlin. Runtime benchmarks compare
equivalent results against handwritten JDBC.

```sh
smie bundle
python3 scripts/verify-release.py
smie run benchmarks --main no.beint.vev.benchmark.BuildPerformance -- \
  "$PWD/test-fixtures/reai/migration" "$PWD/.smie/benchmarks/build-performance.json"
smie run benchmarks -- -wi 3 -w 2s -i 5 -r 2s -f 3 -foe true -prof gc -rf json -rff "$PWD/.smie/benchmarks/results.json"
python3 scripts/check-performance.py
```

Run measurements without competing builds. For a quick run use
`-wi 2 -w 500ms -i 3 -r 500ms -f 2`. `smie run benchmarks -- SettingsWriteBenchmark`
selects a focused investigation; `check-performance.py` needs the complete matrix.

The paired JDBC workloads cover five-row projections, 600-row ledger reads, 1/100/600-row
pages, INSERT RETURNING and 1/32/512-row bulk writes.

The runtime JAR is about 43 KB and needs only `java.base`, `java.sql` and the application's pgjdbc.

## Settings write benchmark

The project-settings workload uses the real schema and equivalent stored numeric values.
It covers insert, changed update and unchanged saves, each with a nullable or non-null rate.
Every trial checks returned and stored state before timing, comparing Vev's atomic upsert SQL
against handwritten JDBC executing the same SQL.

## Correctness and CI

The schema corpus contains 432 ReAI tables, views, functions, indexes, constraints and
triggers, with pinned provenance. Execution fixtures are synthetic: three tenants,
900 vouchers and 1,800 postings. The suite checks supported column mappings, invalid SQL,
nullability, arrays, tenant isolation, constraints, concurrent writes and failure cleanup.
Write coverage includes old/new RETURNING values, triggers, generated columns,
nullable upserts, concurrent first saves, optimistic conflicts, serialization/deadlock SQLSTATE,
lock timeouts, read-only enforcement, savepoints and rollback after decoding failures.
Generated query methods execute at their JVM slot boundaries; oversized inputs fail generation.
Single-query file tests reject additional statements and query contracts, including
markers after terminated SQL. Quoted/commented markers remain SQL text. Tests cover
unknown/duplicate directives, SQLSTATE diagnostics, stable generation and stale output removal.
`scripts/verify-release.py` builds and runs an independent Kotlin and Java application on the release bundle.

`check-performance.py` requires all paired JDBC variants, complete forks and iterations, and the build
report. It fails on gross timing, allocation and build regressions.

Benchmark clusters disable durability; write benchmarks roll back to preserve their data.
They measure mapping/query execution, rather than durable commits, network latency or
production contention. PostgreSQL permissions and business invariants also need application
execution tests. The ReAI trial validates its generated queries against current migrations
and compares behavior on the restored local database.
