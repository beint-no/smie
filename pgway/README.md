# Pgway

Convention-first PostgreSQL schema migrations.

Pgway is a focused, first-principles replacement for Flyway with one clear way to do things: no multi-database abstractions, no legacy compatibility shims, no baseline machinery, no repeatable scripts, zero runtime dependencies in `core`. The [Smie](../README.md) build tool verifies every migration against a real PostgreSQL at build time.

Requires the latest JDK and PostgreSQL.

## Modules

- **`no.beint.pgway:core`** — Zero-dependency PostgreSQL 19+ migration engine. Supply pgjdbc and your `DataSource` / pool.
- **`no.beint.pgway:spring`** — Convention-first Spring Boot 4 auto-configuration (`PgwayAutoConfiguration`), immutable `PgwayProperties` record, `DatabaseInitializerDetector` (runs before JPA/Hibernate and JDBC beans), and `SchemaManagementProvider`.
- **`no.beint.pgway:checks`** — What Smie runs during the build: replay, schema lint and compaction. Never part of an application.

## Conventions (one way to do things)

- **Migrations location:** always `src/main/resources/db/migration` (`classpath*:db/migration/**/*.sql`).
- **Naming:** strictly positive integer versions without leading zeros: `V1__schema.sql`, `V2__add_index.sql`, ... (`^V([1-9][0-9]*)__(.+)\.sql$`). Non-`.sql` files (such as `AGENTS.md`) are ignored.
- **History table (`pgway_history`):** compact, column-Tetris aligned table in the target schema (default `public`; non-`public` schemas are created automatically) with `version integer PRIMARY KEY` and 32-byte raw SHA-256 `checksum bytea`.
- **Fast lock-free startup:** steady-state up-to-date startups complete via a lock-free read-only check without lexing already-applied SQL scripts or taking an advisory lock; pending migrations serialize under a bounded session advisory lock.
- **Atomic transactional DDL:** transactional migrations commit their `pgway_history` row in the **same transaction** as the DDL. Failed transactional migrations roll back cleanly without leaving dirty history rows.
- **Inline `-- pgway:` directives:** configure non-transactional execution (`CREATE INDEX CONCURRENTLY`) and per-migration timeouts directly at the top of the `.sql` file (no `.sql.conf` sidecars):
  ```sql
  -- pgway: transaction=false
  -- pgway: lock_timeout=10s
  -- pgway: statement_timeout=5min
  CREATE INDEX CONCURRENTLY users_email_idx ON users (email);
  ```
  Unknown, duplicate, or misplaced directives fail the build.
- **JDK 27 `ScopedValue` context:** `Pgway.currentMigration()` exposes an immutable `MigrationContext` (`schema`, `version`, `script`, `checksum`, `startedAt`) to `MigrationListener`s with zero `ThreadLocal` leaks.
- **Fail-closed on non-empty schemas:** if `pgway_history` does not exist and the target schema already contains user tables/objects, `migrate()` and `validate()` refuse to proceed instead of replaying `V1..Vn` against an existing database (extension-owned objects are ignored).
- **Seamless migration compaction (`smie compact`):** squash `V1..Vn` into a single, compact, idiomatic `V1` schema file (folding `ALTER TABLE` changes directly into `CREATE TABLE`, omitting PG-default names and `USING btree`, preserving PG 19 `VIRTUAL`/`STORED` columns, storage settings, views, functions, triggers, comments, and conditional external-role grant blocks). Before rewriting any file, it proves against PostgreSQL 19+ that no tables contain seed rows, that the compacted `V1` is 100% catalog-equivalent to `V1..Vn`, and that existing `V1..Vn` databases auto-compact their `pgway_history` via the embedded `-- pgway: replaces=V<n>:<chain-sha256>` directive on next startup (zero manual DB patching). Anything it cannot reproduce (row-level security, privileges, view options such as `security_invoker`, extended statistics, ...) makes it fail with a list of the differences and leaves every file untouched.
- **Build-time schema lint (`smie check`):** inspects the live PostgreSQL 19+ catalog right after replay to catch redundant B-tree indexes, unreferenced composite `UNIQUE` constraints containing the primary key, non-composite foreign keys between tenant-scoped tables, and (optionally) explicit `CONSTRAINT` / `INDEX` names in migration SQL.

## Usage

### Build-time verification, linting, and compaction

[Smie](../README.md) replays and lints the migrations in `src/main/resources/db/migration` as part of
`smie check`. Turn it on in the module that has them:

```toml
[pgway]
enabled = true
schema = "utin"                       # default: public
tenant_column = "tenant_id"           # optional; enforces composite tenant foreign keys
allowed_cross_tenant_fks = ["audit_links.source_id"]
forbid_explicit_names = true          # default: false
```

`smie compact` squashes `V1..Vn` into a verified `V1`.

### Spring Boot 4 (`no.beint.pgway:spring`)

With `pgway = "7.0.0"` in `[workspace]`, add `no.beint.pgway:spring` alongside `org.postgresql:postgresql`. **Zero configuration** is needed for the default `public` schema. Available properties under `pgway.*`:

| Property | Default | Purpose |
|---|---|---|
| `pgway.enabled` | `true` | Disable in tests without a database (also backs off automatically when no `DataSource` bean exists) |
| `pgway.schema` | `public` | Target PostgreSQL schema |
| `pgway.lock-timeout` | `30s` | Timeout acquiring Pgway's session advisory lock |
| `pgway.migration-lock-timeout` | unset | Default `lock_timeout` per migration |
| `pgway.migration-statement-timeout` | unset | Default `statement_timeout` per migration |

### Programmatic (`no.beint.pgway:core`)

```java
Pgway pgway = Pgway.configure()
    .dataSource(dataSource)
    .directory(migrationsDir)
    .create();

MigrationResult result = pgway.migrate();
```

## Building and testing

Requires the latest JDK and the PostgreSQL server binaries (`postgres`, `initdb`, `pg_ctl`).

```shell
smie bundle
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
