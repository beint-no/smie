package worker_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/worker"
)

func compileJava(t *testing.T, p *worker.Pool, body string) worker.Response {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "A.java")
	if err := os.WriteFile(src, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, err := p.Compile(worker.CompileRequest{JavaFiles: []string{src}, OutDir: filepath.Join(dir, "out")})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestWorkerLifecycle(t *testing.T) {
	testkit.Home(t)

	// Many builds starting at once share one process.
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			p := worker.NewPool(nil, 1)
			defer p.Close()
			if r := compileJava(t, p, "class A {}"); !r.OK {
				t.Errorf("%+v", r)
			}
		})
	}
	wg.Wait()
	running := worker.Running()
	if len(running) != 1 {
		t.Fatalf("want one worker, got %+v", running)
	}

	p := worker.NewPool(nil, 1)
	defer p.Close()
	if r := compileJava(t, p, "class A { int x = \"\"; }"); r.OK || len(r.Diagnostics) != 1 || !strings.Contains(r.Diagnostics[0].Message, "incompatible types") {
		t.Fatalf("%+v", r)
	}

	// A build survives the death of the worker.
	if err := syscall.Kill(running[0].PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if r := compileJava(t, p, "class A {}"); !r.OK {
		t.Fatalf("%+v", r)
	}
	if n := worker.StopAll(); n != 1 {
		t.Fatalf("stopped %d workers", n)
	}
	if left := worker.Running(); len(left) != 0 {
		t.Fatalf("still running: %+v", left)
	}
}
