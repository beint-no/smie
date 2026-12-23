package checks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/worker"
)

// runModuleDepsCheck verifies zero unused project dependencies across all library modules
// (hybrid JDK 27 ClassFile constant-pool + resources + Kotlin/Java source check, CAS-cached).
func runModuleDepsCheck(
	proj *config.Project,
	buildRes *graph.BuildResult,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	noCache bool,
) error {
	h := sha256.New()
	h.Write([]byte("module-deps:v1\n"))

	specs := make([]string, 0, len(buildRes.ModuleOrder))
	for _, id := range buildRes.ModuleOrder {
		m := proj.Modules[id]
		mr := buildRes.Modules[id]
		jarPath := ""
		jarKey := "empty"
		if mr != nil && mr.JarPath != "" {
			if mr.CachedJarPath != "" {
				jarPath = mr.CachedJarPath
			} else {
				jarPath = mr.JarPath
			}
			jarKey = mr.CacheKey
		}
		isBoot := m.Type == "spring-boot"
		hasExtApi := len(m.MavenAPIDeps) > 0
		projDeps := strings.Join(m.ProjectDeps, ",")
		apiDeps := strings.Join(m.ProjectAPIDeps, ",")

		spec := fmt.Sprintf("%s\t%s\t%s\t%v\t%v\t%s\t%s", id, m.Dir, jarPath, isBoot, hasExtApi, projDeps, apiDeps)
		specs = append(specs, spec)

		h.Write([]byte(id + ":" + jarKey + ":" + projDeps + ":" + apiDeps + "\n"))
		if tf := filepath.Join(m.Dir, "smie.toml"); true {
			if _, err := os.Stat(tf); err == nil {
				if fh, err := sc.HashFile(tf); err == nil {
					h.Write([]byte("toml:" + id + "=" + fh + "\n"))
				}
			}
		}
	}

	cacheKey := hex.EncodeToString(h.Sum(nil))
	if !noCache && store.HasTestPass(cacheKey) {
		return nil
	}

	resp, err := pool.VerifyModuleDeps(specs)
	if err != nil {
		return err
	}
	if !resp.OK {
		if resp.Error != "" {
			return fmt.Errorf("%s", resp.Error)
		}
		return fmt.Errorf("module dependency check failed")
	}

	_ = store.PutTestPass(cacheKey, []byte("ok"))
	return nil
}
