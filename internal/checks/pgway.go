package checks

import (
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/worker"
)

// runPgwayVerify replays the migrations in an empty database and lints the schema, unless the same Pgway already passed them.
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
	migDir := proj.Path(m, m.Pgway.Migrations)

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

	cp, pgwayKey, err := graph.ToolClasspath(buildRes.Deps, graph.PgwayTool(proj))
	if err != nil {
		return err
	}

	kh := cache.NewKey()
	kh.Write([]byte("pgway-verify:v2\n"))
	kh.Write([]byte("pg=" + pgVer + "\n"))
	kh.Write([]byte("pgway=" + pgwayKey + "\n"))
	kh.Write([]byte("schema=" + m.Pgway.Schema + "\n"))
	kh.Write([]byte("mig=" + migHash + "\n"))
	kh.Write([]byte(fmt.Sprintf("lint=%v:%v:%s:%s:%v\n", lintRedundant, lintUnrefUnique, m.Pgway.TenantColumn, allowedFKs, m.Pgway.ForbidExplicitNames)))
	cacheKey := hex.EncodeToString(kh.Sum(nil))

	if !noCache && store.Passed(cacheKey) {
		return nil
	}

	info, err := pgcluster.EnsureRunning()
	if err != nil {
		return err
	}

	dbName := fmt.Sprintf("pgway_%s_%d", cacheKey[:16], os.Getpid())
	pgcluster.DropDatabase(info, dbName)
	if err := pgcluster.CreateDatabase(info, dbName); err != nil {
		return err
	}
	defer pgcluster.DropDatabase(info, dbName)
	err = pool.RunTool(cp, graph.PgwayChecks, append([]string{"verify",
		"--migrations", migDir, "--schema", m.Pgway.Schema,
		"--url", info.DatabaseURL(dbName), "--user", info.User, "--password", info.Password,
		"--lint-redundant-indexes", fmt.Sprint(lintRedundant), "--lint-unreferenced-unique", fmt.Sprint(lintUnrefUnique),
		"--tenant-column", m.Pgway.TenantColumn, "--forbid-explicit-names", fmt.Sprint(m.Pgway.ForbidExplicitNames),
	}, option("--allow-foreign-key", m.Pgway.AllowedCrossTenantFKs)...)...)
	if err != nil {
		return fmt.Errorf("pgway verify (%s): %w", m.ID, err)
	}

	_ = store.PutPassed(cacheKey)
	return nil
}
