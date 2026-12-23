package checks

import (
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/worker"
)

//go:embed pgway/SchemaLinter.java
var embeddedSchemaLinterJava string

// runPgwayVerify runs Pgway offline SQL validation + idempotent replay + full SchemaLinter
// (redundant indexes, unreferenced composite unique, non-composite tenant FKs, forbid explicit names)
// IN-PROCESS inside the warm SmieWorker against a clean DB in ~/.smie/pg19/, with CAS caching.
func runPgwayVerify(
	proj *config.Project,
	m *config.Module,
	buildRes *graph.BuildResult,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	noCache bool,
) error {
	if m.Pgway == nil || !m.Pgway.Enabled || proj.Pgway == "" {
		return nil
	}
	migDir := m.Pgway.Migrations
	if !filepath.IsAbs(migDir) {
		cand := filepath.Join(m.Dir, migDir)
		if _, err := os.Stat(cand); err == nil {
			migDir = cand
		} else {
			migDir = filepath.Join(proj.RootDir, migDir)
		}
	}
	if info, err := os.Stat(migDir); err != nil || !info.IsDir() {
		return nil
	}

	_, pgVer, err := pgcluster.FindPostgres19Bin()
	if err != nil {
		return err
	}
	migHash, err := sc.HashDir(migDir)
	if err != nil {
		return err
	}

	lintRedundant := config.BoolVal(m.Pgway.LintRedundantIndexes, true)
	lintUnrefUnique := config.BoolVal(m.Pgway.LintUnreferencedCompositeUnique, true)
	allowedFKs := strings.Join(m.Pgway.AllowedCrossTenantFKs, "\n")

	cp, err := toolPaths(buildRes, graph.PgwayTool(proj))
	if err != nil {
		return err
	}

	kh := cache.NewKey()
	kh.Write([]byte("pgway-verify:v2\n"))
	kh.Write([]byte("pg=" + pgVer + "\n"))
	kh.Write([]byte("pgway=" + strings.Join(cp, ";") + "\n"))
	kh.Write([]byte("schema=" + m.Pgway.Schema + "\n"))
	kh.Write([]byte("mig=" + migHash + "\n"))
	kh.Write([]byte(fmt.Sprintf("lint=%v:%v:%s:%s:%v\n", lintRedundant, lintUnrefUnique, m.Pgway.TenantColumn, allowedFKs, m.Pgway.ForbidExplicitNames)))
	cacheKey := hex.EncodeToString(kh.Sum(nil))

	if !noCache && store.Passed(cacheKey) {
		return nil
	}

	toolDir, err := worker.CompileTool("pgway-verifier", map[string]string{
		"SchemaLinter.java":      embeddedSchemaLinterJava,
		"SmiePgwayVerifier.java": pgwayVerifierJava,
	}, cp)
	if err != nil {
		return err
	}

	info, err := pgcluster.EnsureRunning()
	if err != nil {
		return err
	}

	dbName := fmt.Sprintf("pgway_%s_%d", cacheKey[:16], os.Getpid())
	defer pgcluster.DropDatabase(info, dbName)
	fullCp := append([]string{toolDir}, cp...)
	resp, err := pool.JavaExec(fullCp, "smie.pgway.SmiePgwayVerifier", []string{
		migDir,
		m.Pgway.Schema,
		info.MaintenanceURL(),
		info.User,
		info.Password,
		dbName,
		fmt.Sprint(lintRedundant),
		fmt.Sprint(lintUnrefUnique),
		m.Pgway.TenantColumn,
		allowedFKs,
		fmt.Sprint(m.Pgway.ForbidExplicitNames),
	})
	if err != nil {
		return fmt.Errorf("pgway verify (%s): %w", m.ID, err)
	}
	if !resp.OK {
		if resp.Error != "" {
			return fmt.Errorf("pgway verify (%s): %s", m.ID, resp.Error)
		}
		if len(resp.Diagnostics) > 0 {
			return fmt.Errorf("pgway verify (%s): %s", m.ID, resp.Diagnostics[0].Message)
		}
		return fmt.Errorf("pgway verify (%s) failed", m.ID)
	}

	_ = store.PutPassed(cacheKey)
	return nil
}

const pgwayVerifierJava = `package smie.pgway;

import no.beint.pgway.*;
import org.postgresql.ds.PGSimpleDataSource;
import java.nio.file.*;
import java.sql.*;
import java.util.*;

public class SmiePgwayVerifier {
    public static void main(String[] args) throws Exception {
        Path migDir = Paths.get(args[0]);
        String schema = args[1];
        String maintUrl = args[2];
        String user = args[3];
        String password = args[4];
        String dbName = args[5];
        boolean lintRedundant = Boolean.parseBoolean(args[6]);
        boolean lintUnrefUnique = Boolean.parseBoolean(args[7]);
        String tenantCol = args[8];
        Set<String> allowedFKs = new LinkedHashSet<>();
        if (!args[9].isBlank()) {
            for (String s : args[9].split("\n")) {
                if (!s.isBlank()) allowedFKs.add(s.trim());
            }
        }
        boolean forbidExplicit = Boolean.parseBoolean(args[10]);

        List<RawMigrationResource> snapshot = new FilesystemMigrationSource(migDir).load();
        MigrationSource source = () -> snapshot;

        // 1. Offline validation
        ValidationResult offline = Pgway.validateSource(source);
        if (!offline.valid()) {
            throw new PgwayValidationException(offline.issues());
        }

        // 2. Recreate clean DB in shared Postgres 19 cluster (use PGSimpleDataSource directly to avoid DriverManager classloader caching)
        PGSimpleDataSource maintDs = new PGSimpleDataSource();
        maintDs.setUrl(maintUrl);
        maintDs.setUser(user);
        maintDs.setPassword(password);
        try (Connection c = maintDs.getConnection();
             Statement st = c.createStatement()) {
            st.execute("DROP DATABASE IF EXISTS " + dbName);
            st.execute("CREATE DATABASE " + dbName);
        }

        String dbUrl = maintUrl.substring(0, maintUrl.lastIndexOf('/') + 1) + dbName;
        PGSimpleDataSource ds = new PGSimpleDataSource();
        ds.setUrl(dbUrl);
        ds.setUser(user);
        ds.setPassword(password);

        // 3. Full replay + validate + idempotency check
        Pgway pgway = Pgway.configure()
                .dataSource(ds)
                .schema(schema)
                .source(source)
                .create();
        MigrationResult first = pgway.migrate();
        if (first.appliedCount() == 0) {
            throw new IllegalStateException("No SQL migrations found in " + migDir);
        }
        pgway.validateOrThrow();
        MigrationResult second = pgway.migrate();
        if (second.appliedCount() != 0) {
            throw new IllegalStateException("Pgway migrations are not idempotent: applied " + second.appliedCount() + " on second run");
        }

        // 4. SchemaLinter (redundant indexes, unreferenced composite unique, tenant FKs, explicit names)
        try (Connection conn = ds.getConnection()) {
            var cfg = new SchemaLinter.LintConfig(lintRedundant, lintUnrefUnique, tenantCol, allowedFKs, forbidExplicit);
            List<SchemaLinter.LintViolation> violations = SchemaLinter.lint(conn, schema, snapshot, cfg);
            if (!violations.isEmpty()) {
                throw new IllegalStateException(SchemaLinter.formatReport(violations));
            }
        }
    }
}
`
