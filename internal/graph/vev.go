package graph

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/worker"
)

// RunModuleVev runs Vev SQL codegen for a module (with CAS caching and shared persistent Postgres 19).
// Returns (generatedKotlinDir, relationsManifestPath, err).
func RunModuleVev(
	proj *config.Project,
	m *config.Module,
	artifacts map[string]*maven.ResolvedArtifact,
	closures map[string][]string,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	noCache bool,
) (string, string, error) {
	if m.Vev == nil || !m.Vev.Enabled {
		return "", "", nil
	}

	queriesDir := resolveModOrRoot(proj, m, m.Vev.Queries)
	if info, err := os.Stat(queriesDir); err != nil || !info.IsDir() {
		return "", "", nil
	}
	// Check if there are any .sql files
	sqlFiles, err := cache.CollectFiles(queriesDir, []string{"."}, []string{".sql"})
	if err != nil || len(sqlFiles) == 0 {
		return "", "", nil
	}

	migrationsDir := resolveRootOrMod(proj, m, m.Vev.Migrations)
	fixturesDir := ""
	if m.Vev.Fixtures != "" {
		fixturesDir = resolveModOrRoot(proj, m, m.Vev.Fixtures)
	}

	_, pgVer, err := pgcluster.FindPostgres19Bin()
	if err != nil {
		return "", "", err
	}

	migHash, err := sc.HashDir(migrationsDir)
	if err != nil {
		return "", "", fmt.Errorf("hash migrations %s: %w", migrationsDir, err)
	}
	fixHash := "none"
	if fixturesDir != "" {
		fixHash, _ = sc.HashDir(fixturesDir)
	}
	qHash, err := sc.HashDir(queriesDir)
	if err != nil {
		return "", "", fmt.Errorf("hash queries %s: %w", queriesDir, err)
	}

	// Build Vev compiler classpath
	vevCoord := "no.beint.vev:compiler:" + proj.Vev
	var vevCp []string
	var vevHashParts []string
	for _, ga := range closures[vevCoord] {
		if art, ok := artifacts[ga]; ok && art.Path != "" {
			vevCp = append(vevCp, art.Path)
			vevHashParts = append(vevHashParts, ga+"="+art.SHA256)
		}
	}
	sort.Strings(vevCp)
	sort.Strings(vevHashParts)

	kh := sha256.New()
	kh.Write([]byte("vev:v1\n"))
	kh.Write([]byte("pg=" + pgVer + "\n"))
	kh.Write([]byte("vev=" + strings.Join(vevHashParts, ";") + "\n"))
	kh.Write([]byte("mig=" + migHash + "\n"))
	kh.Write([]byte("fix=" + fixHash + "\n"))
	kh.Write([]byte("qry=" + qHash + "\n"))
	kh.Write([]byte("pkg=" + m.Vev.Package + "\n"))
	kh.Write([]byte("cls=" + m.Vev.ClassName + "\n"))
	cacheKey := hex.EncodeToString(kh.Sum(nil))

	vevBase := filepath.Join(proj.RootDir, ".smie", "vev", safeName(m.ID))
	srcOut := filepath.Join(vevBase, "src")
	relOut := filepath.Join(vevBase, "relations.txt")

	if !noCache && store.GetDir(cacheKey, vevBase) {
		return srcOut, relOut, nil
	}

	// Schema database name is content-addressed by (pgVer, migrations, fixtures)
	sh := sha256.New()
	sh.Write([]byte(pgVer + "\n" + migHash + "\n" + fixHash))
	dbName := "vev_" + hex.EncodeToString(sh.Sum(nil))[:24]

	pgInfo, err := pgcluster.WithMigratedDatabase(dbName, func(info pgcluster.Info) error {
		migArgs := []string{
			"--mode", "migrate",
			"--migrations", migrationsDir,
			"--url", info.MaintenanceURL(),
			"--user", info.User,
			"--password", info.Password,
			"--database", dbName,
		}
		if fixturesDir != "" {
			migArgs = append(migArgs, "--fixtures", fixturesDir)
		}
		resp, err := pool.RunVev(vevCp, migArgs)
		if err != nil {
			return err
		}
		if !resp.OK {
			return fmt.Errorf("vev migrate failed: %s", formatRespError(resp))
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}

	_ = os.RemoveAll(vevBase)
	if err := os.MkdirAll(srcOut, 0o755); err != nil {
		return "", "", err
	}

	compArgs := []string{
		"--mode", "compile",
		"--queries", queriesDir,
		"--output", srcOut,
		"--relations-manifest", relOut,
		"--package", m.Vev.Package,
		"--class", m.Vev.ClassName,
		"--url", pgInfo.MaintenanceURL(),
		"--user", pgInfo.User,
		"--password", pgInfo.Password,
		"--database", dbName,
	}
	if fixturesDir != "" {
		compArgs = append(compArgs, "--fixtures", fixturesDir)
	}

	resp, err := pool.RunVev(vevCp, compArgs)
	if err != nil {
		return "", "", err
	}
	if !resp.OK {
		return "", "", fmt.Errorf("vev compile (%s): %s", m.ID, formatRespError(resp))
	}

	_ = store.PutDir(cacheKey, vevBase)
	return srcOut, relOut, nil
}

func resolveModOrRoot(proj *config.Project, m *config.Module, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	if strings.HasPrefix(p, "$ROOT/") {
		return filepath.Join(proj.RootDir, strings.TrimPrefix(p, "$ROOT/"))
	}
	cand := filepath.Join(m.Dir, p)
	if _, err := os.Stat(cand); err == nil {
		return cand
	}
	return cand
}

func resolveRootOrMod(proj *config.Project, m *config.Module, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	if strings.HasPrefix(p, "$ROOT/") {
		return filepath.Join(proj.RootDir, strings.TrimPrefix(p, "$ROOT/"))
	}
	// Check module-relative first, then workspace-root-relative (e.g. "db/src/main/resources/db/migration")
	modCand := filepath.Join(m.Dir, p)
	if _, err := os.Stat(modCand); err == nil {
		return modCand
	}
	rootCand := filepath.Join(proj.RootDir, p)
	if _, err := os.Stat(rootCand); err == nil {
		return rootCand
	}
	return rootCand
}

func formatRespError(resp worker.Response) string {
	if resp.Error != "" {
		return resp.Error
	}
	var parts []string
	for _, d := range resp.Diagnostics {
		parts = append(parts, d.Message)
	}
	return strings.Join(parts, "\n")
}
