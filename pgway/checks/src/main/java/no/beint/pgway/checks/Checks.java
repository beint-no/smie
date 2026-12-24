package no.beint.pgway.checks;

import java.nio.file.Files;
import java.nio.file.Path;
import java.sql.Connection;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import no.beint.pgway.FilesystemMigrationSource;
import no.beint.pgway.MigrationSource;
import no.beint.pgway.Pgway;
import no.beint.pgway.PgwayValidationException;
import no.beint.pgway.RawMigrationResource;

/**
 * Command-line entry point for build tools: {@code verify} or {@code compact}, then options as {@code --name value},
 * which may repeat. Both work in empty databases that the caller created. A failure throws with a message for the developer.
 */
public final class Checks {
    private Checks() {}

    public static void main(String[] args) throws Exception {
        if (args.length % 2 == 0) throw new IllegalArgumentException("Expected a command and pairs of --option value");
        var options = new HashMap<String, List<String>>();
        for (int i = 1; i < args.length; i += 2) options.computeIfAbsent(args[i], ignored -> new ArrayList<>()).add(args[i + 1]);
        switch (args[0]) {
            case "verify" -> verify(options);
            case "compact" -> compact(options);
            default -> throw new IllegalArgumentException("Unknown command " + args[0]);
        }
    }

    /** Validates the files, replays them twice in an empty database, and lints the schema they create. */
    private static void verify(Map<String, List<String>> options) throws Exception {
        var directory = Path.of(one(options, "--migrations"));
        var schema = one(options, "--schema");
        List<RawMigrationResource> migrations = new FilesystemMigrationSource(directory).load();
        MigrationSource source = () -> migrations;
        var offline = Pgway.validateSource(source);
        if (!offline.valid()) throw new PgwayValidationException(offline.issues());

        var database = MigrationCompactor.database(one(options, "--url"), one(options, "--user"), one(options, "--password"));
        var pgway = Pgway.configure().dataSource(database).schema(schema).source(source).create();
        if (pgway.migrate().appliedCount() == 0) throw new IllegalStateException("No SQL migrations found in " + directory);
        pgway.validateOrThrow();
        int again = pgway.migrate().appliedCount();
        if (again != 0) {
            throw new IllegalStateException("Pgway migrations are not idempotent: applied " + again + " on second run");
        }

        var lint = new SchemaLinter.LintConfig(flag(options, "--lint-redundant-indexes"), flag(options, "--lint-unreferenced-unique"),
            one(options, "--tenant-column"), Set.copyOf(options.getOrDefault("--allow-foreign-key", List.of())),
            flag(options, "--forbid-explicit-names"));
        try (Connection connection = database.getConnection()) {
            var violations = SchemaLinter.lint(connection, schema, migrations, lint);
            if (!violations.isEmpty()) throw new IllegalStateException(SchemaLinter.formatReport(violations));
        }
    }

    private static void compact(Map<String, List<String>> options) throws Exception {
        var user = one(options, "--user");
        var password = one(options, "--password");
        var summary = MigrationCompactor.compact(Path.of(one(options, "--migrations")), one(options, "--schema"),
            MigrationCompactor.database(one(options, "--original-url"), user, password),
            MigrationCompactor.database(one(options, "--compacted-url"), user, password));
        Files.writeString(Path.of(one(options, "--report")), summary.describe());
    }

    private static boolean flag(Map<String, List<String>> options, String name) {
        return Boolean.parseBoolean(one(options, name));
    }

    private static String one(Map<String, List<String>> options, String name) {
        var values = options.getOrDefault(name, List.of());
        if (values.size() != 1) throw new IllegalArgumentException("Expected one " + name);
        return values.getFirst();
    }
}
