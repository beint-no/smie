package checks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/pgcluster"
	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/testkit/library"
)

func TestVevChecks(t *testing.T) {
	if _, _, err := pgcluster.FindPostgres19Bin(); err != nil {
		t.Skip(err)
	}
	testkit.Home(t)
	t.Cleanup(func() { _ = pgcluster.Stop() })
	dir := t.TempDir()
	copyIn := func(from string) {
		root := filepath.Join("testdata/vev", from)
		err := filepath.WalkDir(root, func(path string, de os.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			return cache.CopySource(path, filepath.Join(dir, rel))
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	copyIn("broken")
	toml, err := os.ReadFile(filepath.Join(dir, "smie.toml"))
	if err != nil {
		t.Fatal(err)
	}
	testkit.Write(t, dir, map[string]string{"smie.toml": strings.Replace(string(toml), "LIBRARY\n", library.Use(t, "vev"), 1)})
	run := func() map[string]string {
		t.Helper()
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		built, err := graph.Build(proj, graph.BuildOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !built.OK {
			for id, m := range built.Modules {
				t.Errorf("%s: %s %+v", id, m.Error, m.Diagnostics)
			}
			t.FailNow()
		}
		res, err := RunAll(proj, built, 2, false)
		if err != nil {
			t.Fatal(err)
		}
		reports := map[string]string{}
		for _, r := range res.Results {
			reports[r.Name] += r.Error
		}
		return reports
	}

	reports := run()
	expect := func(check string, found, silent []string) {
		t.Helper()
		for _, s := range found {
			if !strings.Contains(reports[check], s) {
				t.Errorf("%s does not report %q", check, s)
			}
		}
		for _, s := range silent {
			if strings.Contains(reports[check], s) {
				t.Errorf("%s reports %q", check, s)
			}
		}
		if t.Failed() {
			t.Log(reports[check])
		}
	}
	expect("vev-query-usage", []string{"src/main/sql/unused.sql (Queries.unused)"}, []string{"find.sql", "rename.sql", "export.sql", "findAlpha.sql"})
	expect("vev-table-usage", []string{"public.obsolete_table"}, []string{"public.alpha", "public.beta", "public.trigger_audit", "ignored_schema_table"})
	expect("vev-call-graph", []string{
		"violations (21)",
		"sample.Service.badRead [read]",
		"ISOLATION-ELEVATION: sample.Service.badIsolation",
		"NESTED-ISOLATED: sample.Service.badIsolated",
		"ESCAPED-SCOPE: sample.Service.badEscaped",
		"NESTED-EXPLICIT-TENANT: sample.Service.badTenantSwitch",
		"EXTERNAL-IO-IN-TX: sample.Service.badExternalIo [write]",
		"EXTERNAL-IO-IN-TX: sample.Service.badExternalIoInWriteNew [writeNew]",
		"badApollo$0 [ApolloCall.execute]", "badSocket$0 [Socket.connect]", "badSslFactory$0 [SSLSocketFactory.createSocket]", "badDns$0 [Lookup.run]",
		"sample.EdgeCases.badForEach [read]", "sample.EdgeCases.badComputeIfAbsent [read]", "sample.EdgeCases.badOptionalOrElse [read]",
		"EXTERNAL-IO-IN-TX: sample.EdgeCases.badRunBlocking [write]",
		"$0 -> sample.EdgeCases.onOrder", "$0 -> sample.EdgeCases.onMarker", "[write] -> sample.EdgeCases.onBaseAlert [Lookup.run]",
		"sample.Paths.shortHop -> sample.Paths.sinkWrite", // the shortest way there
		"SCHEDULED-NO-TENANT: sample.Paths.mixedScheduled -> sample.Paths.unboundAmbient -> Db.[tenantRead]",
		"EXTERNAL-IO-IN-TX: sample.Paths.ioInWriteNew [writeNew]",
	}, []string{"safe", "longHop", "cleanRead", "guardedTrack"})

	copyIn("fixed")
	for _, name := range []string{"java/sample/EdgeCases.java", "java/sample/Paths.java", "sql/unused.sql"} {
		if err := os.Remove(filepath.Join(dir, "service/src/main", name)); err != nil {
			t.Fatal(err)
		}
	}
	schema := filepath.Join(dir, "migration/V1__schema.sql")
	text, err := os.ReadFile(schema)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Write(t, dir, map[string]string{"migration/V1__schema.sql": strings.Replace(string(text), "CREATE TABLE obsolete_table(id int PRIMARY KEY);", "", 1)})
	for check, report := range run() {
		if report != "" {
			t.Errorf("%s after fixing everything:\n%s", check, report)
		}
	}
}
