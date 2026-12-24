package graph

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/worker"
)

// Two worktrees with a shared cache are edited, reverted, damaged and built at random, also at the same time. Every build
// must give the program its sources describe, and the same sources must always give the same JARs.
//
// SMIE_RANDOM_STEPS and SMIE_RANDOM_SEED set the length and repeat a run.
func TestRandomEditsAcrossWorktrees(t *testing.T) {
	testkit.Home(t)
	jdk, err := worker.FindJDK()
	if err != nil {
		t.Fatal(err)
	}
	number := func(name string, or int64) int64 {
		if v, err := strconv.ParseInt(os.Getenv(name), 10, 64); err == nil {
			return v
		}
		return or
	}
	seed := number("SMIE_RANDOM_SEED", time.Now().UnixNano())
	rnd := rand.New(rand.NewPCG(uint64(seed), 0))
	t.Logf("SMIE_RANDOM_SEED=%d", seed)

	type state struct{ body, constant, inline, java, resource, signature int }
	modules := []string{"core", "service", "app"}
	write := func(dir string, s state) {
		files := map[string]string{
			"core/src/main/kotlin/Core.kt": fmt.Sprintf("package core\n\nconst val CONSTANT = %d\n\ninline fun inlined(f: () -> Int) = f() + %d\n\nfun body(): Int {\n    return %d\n}\n",
				s.constant, s.inline, s.body),
			"service/src/main/java/service/Service.java": fmt.Sprintf("package service;\n\npublic class Service {\n    public static final int CONSTANT = %d;\n    public static int java() { return CONSTANT + core.CoreKt.body() * 0; }\n}\n", s.java),
			"service/src/main/resources/value.txt":       strconv.Itoa(s.resource),
			"app/src/main/kotlin/Signature.kt":           fmt.Sprintf("package app\n\nfun signature(n: Int%s) = \"%d\"\n", strings.Repeat(", m: Int = 0", s.signature%2), s.signature),
		}
		for name, content := range files {
			path := filepath.Join(dir, name)
			if old, err := os.ReadFile(path); err != nil || string(old) != content {
				testkit.Write(t, dir, map[string]string{name: content})
			}
		}
	}
	want := func(s state) string {
		return fmt.Sprint(s.body, s.constant, 10+s.inline, s.java, s.resource, s.signature)
	}

	fixed := map[string]string{
		"smie.toml":         "[workspace]\nname = \"random\"\nmodules = [\"core\", \"service\", \"app\"]\n",
		"core/smie.toml":    "",
		"service/smie.toml": "deps = [\":core\"]\n",
		"app/smie.toml":     "main = \"app.MainKt\"\ndeps = [\":core\", \":service\"]\n",
		"app/src/main/kotlin/Main.kt": "package app\n\nfun main() {\n    val resource = object {}.javaClass.getResource(\"/value.txt\")!!.readText()\n" +
			"    print(listOf(core.body(), core.CONSTANT, core.inlined { 10 }, service.Service.java(), resource, signature(1)).joinToString(\" \"))\n}\n",
	}
	for i := range incrementalMinFiles {
		fixed[fmt.Sprintf("app/src/main/kotlin/F%d.kt", i)] = fmt.Sprintf("package app\n\nclass F%d\n", i)
	}
	type tree struct {
		dir   string
		state state
	}
	trees := []*tree{{dir: t.TempDir()}, {dir: t.TempDir()}}
	for _, w := range trees {
		testkit.Write(t, w.dir, fixed)
	}

	seen := map[state][32]byte{} // what each state gave the first time, when the program was run
	var mu sync.Mutex
	check := func(w *tree, mode string) error {
		proj, err := config.Load(w.dir)
		if err != nil {
			return err
		}
		res, err := Build(proj, BuildOptions{Jobs: 4, Scratch: mode == "scratch", NoCache: mode == "no-cache"})
		if err != nil || !res.OK {
			detail := ""
			if res != nil {
				for id, m := range res.Modules {
					detail += fmt.Sprintf("\n%s: %s %s %+v", id, m.Status, m.Error, m.Diagnostics)
				}
			}
			return fmt.Errorf("build failed: %v%s", err, detail)
		}
		sum := sha256.New()
		var paths []string
		for _, id := range modules {
			m := res.Modules[id]
			own, errOwn := os.ReadFile(m.JarPath)
			cached, errCached := os.ReadFile(m.CachedJarPath)
			if errOwn != nil || errCached != nil || !bytes.Equal(own, cached) {
				return fmt.Errorf("%s: the JAR in the worktree is not the one in the cache (%s) %v %v", id, m.Status, errOwn, errCached)
			}
			sum.Write(own)
			paths = append(paths, m.JarPath)
		}
		var got [32]byte
		sum.Sum(got[:0])
		mu.Lock()
		first, known := seen[w.state]
		mu.Unlock()
		if known {
			if first != got {
				return fmt.Errorf("the same sources gave different JARs")
			}
			return nil
		}
		libraries, _, _, _, err := ComputeClasspath(proj, proj.Modules["app"], res.Modules, &sync.Mutex{}, res.Deps, "runtime")
		if err != nil {
			return err
		}
		paths = append(paths, libraries...)
		out, err := exec.Command(jdk.Tool("java"), "-cp", strings.Join(paths, ":"), "app.MainKt").CombinedOutput()
		if err != nil || string(out) != want(w.state) {
			return fmt.Errorf("the program printed %q, want %q: %v", out, want(w.state), err)
		}
		mu.Lock()
		seen[w.state] = got
		mu.Unlock()
		return nil
	}

	modes := []string{"edit", "edit", "edit", "scratch", "no-cache"}
	for step := range number("SMIE_RANDOM_STEPS", 40) {
		var wg sync.WaitGroup
		errs := make([]error, len(trees))
		log := make([]string, len(trees))
		both := rnd.IntN(3) == 0
		one := rnd.IntN(len(trees))
		for i, w := range trees {
			if !both && i != one {
				continue
			}
			field := []*int{&w.state.body, &w.state.constant, &w.state.inline, &w.state.java, &w.state.resource, &w.state.signature}[rnd.IntN(6)]
			*field = rnd.IntN(2) // few values, so that most edits go back to something built before
			switch rnd.IntN(12) {
			case 0:
				_ = os.RemoveAll(filepath.Join(w.dir, ".smie"))
			case 1:
				_ = os.Remove(filepath.Join(w.dir, ".smie", "out", modules[rnd.IntN(3)]+".jar"))
			case 2:
				w.state = trees[1-i].state // as switching to the other's branch
			}
			write(w.dir, w.state)
			mode := modes[rnd.IntN(len(modes))]
			log[i] = fmt.Sprintf("%s %+v", mode, w.state)
			wg.Go(func() { errs[i] = check(w, mode) })
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("step %d, worktree %d, %q: %v", step, i, log, err)
			}
		}
	}
	t.Logf("%d different programs", len(seen))
}
