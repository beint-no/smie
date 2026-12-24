package checks

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/worker"
)

// CompactMigrations folds a module's Pgway migrations into one V1 and says what it did. It changes no file unless the
// result creates the same schema and databases that ran the old migrations accept it.
func CompactMigrations(proj *config.Project, m *config.Module, deps *maven.Resolution) (string, error) {
	if m.Pgway == nil || !m.Pgway.Enabled || proj.Pgway == "" {
		return "", fmt.Errorf("module %s has no [pgway] migrations", m.ID)
	}
	cp, _, err := graph.ToolClasspath(deps, graph.PgwayTool(proj))
	if err != nil {
		return "", err
	}
	compilerCp, err := graph.CompilerClasspath(proj, deps)
	if err != nil {
		return "", err
	}
	pool := worker.NewPool(compilerCp, 1)
	defer pool.Close()

	info, err := pgcluster.EnsureRunning()
	if err != nil {
		return "", err
	}
	var names []string
	for _, kind := range []string{"original", "compacted"} {
		name := fmt.Sprintf("pgway_compact_%s_%d", kind, os.Getpid())
		pgcluster.DropDatabase(info, name)
		if err := pgcluster.CreateDatabase(info, name); err != nil {
			return "", err
		}
		defer pgcluster.DropDatabase(info, name)
		names = append(names, name)
	}
	dir, err := os.MkdirTemp("", "smie-compact-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	report := filepath.Join(dir, "report.txt")
	err = pool.RunTool(cp, graph.PgwayChecks, "compact",
		"--migrations", proj.Path(m, m.Pgway.Migrations), "--schema", m.Pgway.Schema, "--user", info.User, "--password", info.Password,
		"--original-url", info.DatabaseURL(names[0]), "--compacted-url", info.DatabaseURL(names[1]), "--report", report)
	if err != nil {
		return "", fmt.Errorf("%s: %w\nNo file was changed", m.ID, err)
	}
	text, err := os.ReadFile(report)
	return string(text), err
}
