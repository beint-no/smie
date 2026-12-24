package checks

import (
	"testing"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/testkit"
)

func TestWorktreesShareThimResults(t *testing.T) {
	var keys []string
	for range 2 {
		dir := t.TempDir()
		testkit.Write(t, dir, map[string]string{
			"smie.toml":                               "[workspace]\nname = \"app\"\nmodules = [\"web\"]\n",
			"web/smie.toml":                           "[thim]\nenabled = true\n",
			"web/src/main/resources/static/a.css":     ".a { color: red }\n",
			"web/src/main/resources/templates/a.html": "<p class=\"a\"></p>\n",
		})
		proj, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		in := collectThimAssetInputs(proj)
		if len(in.cssFiles) != 1 || len(in.extraFiles) != 1 {
			t.Fatalf("%+v", in)
		}
		key, err := in.key(cache.LoadStatCache(dir), in.cssFiles, in.usageFiles, in.extraFiles)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if keys[0] != keys[1] {
		t.Error("the same files have another key in another worktree")
	}
}
