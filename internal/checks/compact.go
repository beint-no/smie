package checks

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/worker"
)

var (
	//go:embed pgway/SchemaCompactor.java
	schemaCompactorJava string
	//go:embed pgway/CatalogSnapshot.java
	catalogSnapshotJava string
	//go:embed pgway/SmiePgwayCompactor.java
	pgwayCompactorJava string
)

// CompactMigrations folds a module's Pgway migrations into one V1 and says what it did. It changes no file unless the
// result creates the same schema and databases that ran the old migrations accept it.
func CompactMigrations(proj *config.Project, m *config.Module, deps *maven.Resolution) (string, error) {
	if m.Pgway == nil || !m.Pgway.Enabled || proj.Pgway == "" {
		return "", fmt.Errorf("module %s has no [pgway] migrations", m.ID)
	}
	arts, err := deps.ToolClasspath(graph.PgwayTool(proj)...)
	if err != nil {
		return "", err
	}
	cp := make([]string, len(arts))
	for i, a := range arts {
		cp[i] = a.Path
	}
	toolDir, err := worker.CompileTool("pgway-compactor", map[string]string{
		"SchemaCompactor.java":    schemaCompactorJava,
		"CatalogSnapshot.java":    catalogSnapshotJava,
		"SmiePgwayCompactor.java": pgwayCompactorJava,
	}, cp)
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
	resp, err := pool.JavaExec(append([]string{toolDir}, cp...), "smie.pgway.SmiePgwayCompactor", []string{
		proj.Path(m, m.Pgway.Migrations), m.Pgway.Schema, info.DatabaseURL(""), info.User, info.Password, names[0], names[1], report,
	})
	if err != nil {
		return "", err
	}
	if !resp.OK {
		reason := resp.Error
		if reason == "" && len(resp.Diagnostics) > 0 {
			reason = resp.Diagnostics[0].Message
		}
		return "", fmt.Errorf("%s: %s\nNo file was changed", m.ID, strings.TrimSpace(reason))
	}
	text, err := os.ReadFile(report)
	return string(text), err
}
