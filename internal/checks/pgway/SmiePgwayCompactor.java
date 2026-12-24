package smie.pgway;

import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.sql.Connection;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.List;
import java.util.Locale;
import java.util.stream.Collectors;
import no.beint.pgway.FilesystemMigrationSource;
import no.beint.pgway.MigrationResult;
import no.beint.pgway.MigrationSource;
import no.beint.pgway.Pgway;
import no.beint.pgway.PgwayValidationException;
import no.beint.pgway.RawMigrationResource;
import no.beint.pgway.SqlScriptParser;
import no.beint.pgway.SqlStatement;
import no.beint.pgway.ValidationResult;
import org.postgresql.ds.PGSimpleDataSource;

/**
 * Folds {@code V1..Vn} into one {@code V1} that starts with {@code -- pgway: replaces=V<n>:<chain-sha256>}, so existing
 * databases rewrite their {@code pgway_history} on the next startup.
 *
 * <p>Before it touches a file it proves, on two empty databases, that no migration inserts rows, that the new {@code V1}
 * creates the same catalog as {@code V1..Vn}, and that a database at {@code V<n>} accepts the new {@code V1}.
 */
public final class SmiePgwayCompactor {
    record Summary(int compactedFromVersion, String script, SchemaCompactor.CompactionOutput output,
                   List<SchemaCompactor.PreservedBlock> preservedBlocks, long originalBytes, long compactedBytes) {}

    /** Arguments: migrations directory, schema, URL prefix, user, password, first database, second database, report. */
    public static void main(String[] args) throws Exception {
        Summary s = compact(Path.of(args[0]), args[1], database(args[2] + args[5], args[3], args[4]),
            database(args[2] + args[6], args[3], args[4]));
        SchemaCompactor.CompactionOutput output = s.output();
        String kept = s.preservedBlocks().isEmpty() ? "" : "Kept " + s.preservedBlocks().size() + " conditional role grant block(s)\n";
        Files.writeString(Path.of(args[7]), kept + ("Compacted V1..V%1$d into %2$s (%3$d tables, %4$d indexes, %5$d views, %6$d functions, "
            + "%7$d triggers; %8$d -> %9$d bytes)\nDeploy it only when V%1$d is already applied in production.\n").formatted(
            s.compactedFromVersion(), s.script(), output.tableCount(), output.indexCount(), output.viewCount(),
            output.functionCount(), output.triggerCount(), s.originalBytes(), s.compactedBytes()));
    }

    static Summary compact(Path migrations, String schema, PGSimpleDataSource original, PGSimpleDataSource compacted)
            throws Exception {
        List<RawMigrationResource> resources = new FilesystemMigrationSource(migrations).load().stream()
            .sorted(Comparator.comparingInt(r -> version(r.name())))
            .toList();
        if (resources.size() < 2) {
            throw new IllegalStateException("Nothing to compact: found " + resources.size() + " migration(s) in " + migrations);
        }
        MigrationSource source = () -> resources;
        requireValid(source);
        String v1 = resources.getFirst().name();
        List<SchemaCompactor.PreservedBlock> roleGrants = extractConditionalRoleGrantBlocks(resources);

        MigrationResult replay = pgway(original, schema, source).migrate();
        int through = replay.currentVersion();
        CatalogSnapshot before;
        SchemaCompactor.CompactionOutput output;
        try (Connection connection = original.getConnection()) {
            List<String> filled = CatalogSnapshot.findNonEmptyTables(connection, schema);
            if (!filled.isEmpty()) {
                throw new IllegalStateException("Cannot compact, because migrations insert rows that would be lost: "
                    + String.join(", ", filled));
            }
            before = CatalogSnapshot.capture(connection, schema);
            output = SchemaCompactor.compact(connection, schema, through, Pgway.historyChainChecksum(replay.applied()), roleGrants);
        }

        byte[] sql = output.sql().getBytes(StandardCharsets.UTF_8);
        MigrationSource compactedSource = () -> List.of(new RawMigrationResource(v1, "compacted:" + v1, sql));
        requireValid(compactedSource);
        Pgway fresh = pgway(compacted, schema, compactedSource);
        fresh.migrate();
        fresh.validateOrThrow();
        List<String> differences;
        try (Connection connection = compacted.getConnection()) {
            differences = before.diff(CatalogSnapshot.capture(connection, schema));
        }
        if (!differences.isEmpty()) {
            throw new IllegalStateException("The compacted " + v1 + " does not create the same schema as V1..V" + through + " ("
                + differences.size() + " differences):\n" + differences.stream().limit(20).collect(Collectors.joining("\n")));
        }

        Pgway upgrade = pgway(original, schema, compactedSource);
        upgrade.validateOrThrow();
        MigrationResult upgraded = upgrade.migrate();
        if (upgraded.compactedFromVersion() != through || upgraded.appliedCount() != 0 || upgraded.currentVersion() != 1) {
            throw new IllegalStateException("A database at V" + through + " does not accept the compacted " + v1 + ": " + upgraded);
        }
        upgrade.validateOrThrow();

        // Write the new V1 before removing the scripts it replaces.
        Files.write(migrations.resolve(v1), sql);
        long originalBytes = 0;
        for (RawMigrationResource resource : resources) {
            originalBytes += resource.bytes().length;
            if (!resource.name().equals(v1)) Files.deleteIfExists(migrations.resolve(resource.name()));
        }
        return new Summary(through, v1, output, roleGrants, originalBytes, sql.length);
    }

    private static Pgway pgway(PGSimpleDataSource database, String schema, MigrationSource source) {
        return Pgway.configure().dataSource(database).schema(schema).source(source).create();
    }

    private static void requireValid(MigrationSource source) {
        ValidationResult result = Pgway.validateSource(source);
        if (!result.valid()) throw new PgwayValidationException(result.issues());
    }

    static PGSimpleDataSource database(String url, String user, String password) {
        var source = new PGSimpleDataSource();
        source.setUrl(url);
        source.setUser(user);
        source.setPassword(password);
        return source;
    }

    /**
     * Detects conditional external-role grant {@code DO} blocks (e.g. {@code IF EXISTS (SELECT FROM pg_roles WHERE ...)}
     * granting privileges to roles provisioned outside migrations) so compaction preserves them verbatim.
     */
    static List<SchemaCompactor.PreservedBlock> extractConditionalRoleGrantBlocks(List<RawMigrationResource> sorted) {
        List<SchemaCompactor.PreservedBlock> preserved = new ArrayList<>();
        for (RawMigrationResource r : sorted) {
            String normalized = SqlScriptParser.normalizeSql(new String(r.bytes(), StandardCharsets.UTF_8));
            SqlScriptParser.ParsedScript parsed = SqlScriptParser.parse(r.name(), normalized);
            for (SqlStatement stmt : parsed.statements()) {
                String sql = stmt.sql().strip();
                String upper = sql.toUpperCase(Locale.ROOT);
                if ((upper.startsWith("DO ") || upper.startsWith("DO$") || upper.startsWith("DO\n"))
                        && upper.contains("PG_ROLES")
                        && (upper.contains("GRANT ") || upper.contains("ALTER DEFAULT PRIVILEGES"))) {
                    preserved.add(new SchemaCompactor.PreservedBlock(r.name(), sql));
                }
            }
        }
        return preserved;
    }

    private static int version(String scriptName) {
        int slash = scriptName.lastIndexOf('/');
        String base = slash >= 0 ? scriptName.substring(slash + 1) : scriptName;
        int sep = base.indexOf("__");
        return Integer.parseInt(base.substring(1, sep));
    }
}
