package checks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/worker"
)

// runPgwayVerify runs Pgway offline SQL validation + idempotent replay against a fresh DB
// in Smie's shared persistent Postgres 19 cluster, with CAS caching by (pgVer, pgwayVer, migrationsHash).
func runPgwayVerify(
	proj *config.Project,
	m *config.Module,
	store *cache.Store,
	sc *cache.StatCache,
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

	kh := sha256.New()
	kh.Write([]byte("pgway-verify:v1\n"))
	kh.Write([]byte("pg=" + pgVer + "\n"))
	kh.Write([]byte("pgway=" + proj.Pgway + "\n"))
	kh.Write([]byte("schema=" + m.Pgway.Schema + "\n"))
	kh.Write([]byte("mig=" + migHash + "\n"))
	cacheKey := hex.EncodeToString(kh.Sum(nil))

	if store.HasTestPass(cacheKey) {
		return nil
	}

	// Resolve pgway:core + postgresql JDBC driver
	res := maven.NewResolver(proj.Repositories)
	arts, _, err := res.ResolveAll([]string{
		"no.beint.pgway:core:" + proj.Pgway,
		"org.postgresql:postgresql:42.7.15",
	}, proj.BOMs)
	if err != nil {
		return fmt.Errorf("resolve pgway:core:%s: %w", proj.Pgway, err)
	}
	var cp []string
	for _, a := range arts {
		if a.Path != "" {
			cp = append(cp, a.Path)
		}
	}
	sort.Strings(cp)

	// Compile tiny PgwayVerifier helper once into ~/.smie/tools/pgway-verifier
	toolDir := filepath.Join(maven.SmieHome(), "tools", "pgway-verifier-v2-"+proj.Pgway)
	if _, err := os.Stat(filepath.Join(toolDir, "SmiePgwayVerifier.class")); err != nil {
		_ = os.MkdirAll(toolDir, 0o755)
		src := filepath.Join(toolDir, "SmiePgwayVerifier.java")
		_ = os.WriteFile(src, []byte(pgwayVerifierJava), 0o644)
		javac := worker.FindJavaTool("javac")
		cmd := exec.Command(javac, "--release", "27", "-cp", strings.Join(cp, string(os.PathListSeparator)), "-d", toolDir, src)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("compile SmiePgwayVerifier: %w\n%s", err, string(out))
		}
	}

	info, err := pgcluster.EnsureRunning()
	if err != nil {
		return err
	}

	dbName := "pgway_" + cacheKey[:20]
	fullCp := append([]string{toolDir}, cp...)
	java := worker.FindJavaTool("java")
	cmd := exec.Command(java,
		"-cp", strings.Join(fullCp, string(os.PathListSeparator)),
		"SmiePgwayVerifier",
		migDir,
		m.Pgway.Schema,
		info.MaintenanceURL(),
		info.User,
		info.Password,
		dbName,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("pgway verify (%s): %w\n%s", m.ID, err, string(out))
	}

	_ = store.PutTestPass(cacheKey, []byte("ok"))
	return nil
}

const pgwayVerifierJava = `import no.beint.pgway.*;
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

        List<RawMigrationResource> snapshot = new FilesystemMigrationSource(migDir).load();
        MigrationSource source = () -> snapshot;

        // 1. Offline validation
        ValidationResult offline = Pgway.validateSource(source);
        if (!offline.valid()) {
            throw new PgwayValidationException(offline.issues());
        }

        // 2. Recreate clean DB in shared Postgres 19 cluster
        try (Connection c = DriverManager.getConnection(maintUrl, user, password);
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
    }
}
`
