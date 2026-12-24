package graph_test

import (
	"testing"
	"time"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/testkit/library"
)

// Deployments use a private worker. It has to end with the build, although KSP leaves threads running.
func TestPrivateWorkerEndsWithTheBuild(t *testing.T) {
	testkit.Home(t)
	uses := library.Use(t, "riss")
	t.Setenv("SMIE_NO_DAEMON", "1")
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"smie.toml":                "[workspace]\nname = \"exit\"\nmodules = [\"app\"]\n" + uses,
		"app/smie.toml":            "[riss]\nenabled = true\nvalidation = true\n",
		"app/src/main/kotlin/A.kt": "class A\n",
	})
	proj, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := graph.Build(proj, graph.BuildOptions{Jobs: 2}); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the build did not end within 30 seconds")
	}
}
