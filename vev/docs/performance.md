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

Run measurements without competing builds. The performance job uses
`-wi 2 -w 500ms -i 3 -r 500ms -f 2` instead. `smie run benchmarks -- SettingsWriteBenchmark`
selects a focused investigation; the CI gate requires the complete matrix.

## Vev 3.0.0 observations

Local macOS arm64, JDK 27.0.1, Kotlin 2.5.0-Beta2, PostgreSQL 19.0 and pgjdbc 42.7.14.
The table uses the quick configuration against optimal `fetchSize = 0` baselines; errors are JMH confidence-interval half-widths.

| Five-row native DTO projection | Mean µs/op | Allocation B/op |
|---|---:|---:|
| Vev | 41.51 ± 3.10 | 1,876 |
| Handwritten JDBC | 38.47 ± 1.19 | 1,858 |

| Paged ledger read (ReAI schema) | Vev µs/op (B/op) | Handwritten JDBC µs/op (B/op) |
|---|---:|---:|
| 1 row | 49.34 ± 4.70 (2,299 B) | 50.10 ± 7.77 (2,303 B) |
| 100 rows | 104.03 ± 9.69 (63,010 B) | 105.92 ± 4.66 (64,600 B) |
| 600 rows | 346.43 ± 12.25 (377,964 B) | 355.98 ± 12.88 (399,808 B) |

For 1,000 varied queries, cold schema setup took 1.658s, SQL description/generation
0.440s and Kotlin compilation 8.615s. Modules sharing migrations reuse one
migrated database.

The paired JDBC workloads cover five-row projections, 600-row ledger reads, 1/100/600-row
pages, INSERT RETURNING and 1/32/512-row bulk writes.

The runtime JAR is about 43 KB and needs only `java.base`, `java.sql` and the application's pgjdbc.

## Settings write benchmark

The project-settings workload uses the real schema and equivalent stored numeric values.
It covers insert, changed update and unchanged saves, each with a nullable or non-null rate.
Every trial checks returned and stored state before timing, comparing Vev's atomic upsert SQL
against handwritten JDBC executing the same SQL (`-PbenchmarkSettingsUpdate=true` runs the
focused changed-update case).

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

Linux and macOS correctness tasks execute against their installed PostgreSQL; compilation
may be cached, test results are not. The opt-in `workflow_dispatch` performance job requires all paired JDBC variants, complete
forks/iterations and the build report, and retains raw JSON as CI artifacts. Gross timing, allocation and build regressions fail.

Benchmark clusters disable durability; write benchmarks roll back to preserve their data.
They measure mapping/query execution, rather than durable commits, network latency or
production contention. PostgreSQL permissions and business invariants also need application
execution tests. The ReAI trial validates its generated queries against current migrations
and compares behavior on the restored local database.
