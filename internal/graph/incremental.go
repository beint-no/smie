package graph

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/worker"
)

// incrementalMinFiles is the module size from which recompiling only the affected files beats compiling everything.
const incrementalMinFiles = 50

// incremental is what the Kotlin compiler keeps between two compilations of a module in one checkout.
type incremental struct {
	dir, key string
	close    func()
}

// takeIncremental claims a module's state for one compilation. It returns nil when another build in this checkout is
// using it. The state is emptied unless it belongs to a finished compilation with the same settings.
func takeIncremental(proj *config.Project, m *config.Module, settings string) (*incremental, error) {
	inc := &incremental{dir: filepath.Join(proj.RootDir, ".smie", "incremental", safeName(m.ID)), key: settings}
	if err := os.MkdirAll(filepath.Dir(inc.dir), 0o755); err != nil {
		return nil, err
	}
	unlock, ok, err := maven.TryLockFile(inc.dir + ".lock")
	if !ok {
		return nil, err
	}
	inc.close = unlock
	// The key is gone while the compiler works, so an interrupted build leaves nothing the next one would trust.
	was, _ := os.ReadFile(inc.keyFile())
	err = os.Remove(inc.keyFile())
	if string(was) != settings {
		err = os.RemoveAll(inc.dir)
	}
	if err = errors.Join(err, os.MkdirAll(inc.dir, 0o755)); err != nil {
		unlock()
		return nil, err
	}
	return inc, nil
}

func (inc *incremental) keyFile() string { return inc.dir + ".key" }

// keep marks the state as usable by the next compilation.
func (inc *incremental) keep() error { return os.WriteFile(inc.keyFile(), []byte(inc.key), 0o644) }

func (inc *incremental) classes() string { return filepath.Join(inc.dir, "classes") }

func (inc *incremental) javaClasses() string { return filepath.Join(inc.dir, "java") }

// classpathSnapshots returns the signatures of every class path entry, computing those the cache does not have.
func classpathSnapshots(proj *config.Project, pool *worker.Pool, store *cache.Store, sc *cache.StatCache, jars []string) ([]string, error) {
	out := make([]string, len(jars))
	errs := make([]error, len(jars))
	var wg sync.WaitGroup
	for i, jar := range jars {
		// Members matter only for our own modules. Libraries change as a whole.
		members := strings.HasPrefix(jar, store.Dir+string(os.PathSeparator))
		wg.Go(func() {
			hash, err := sc.HashFile(jar)
			if err != nil {
				errs[i] = err
				return
			}
			level := "class"
			if members {
				level = "member"
			}
			key := cache.Key("kotlin-snapshot", proj.Kotlin, level, hash)
			out[i], errs[i] = store.Blob(key, func(path string) error { return pool.SnapshotClasspath(jar, path, members) })
		})
	}
	wg.Wait()
	return out, errors.Join(errs...)
}
