package maven

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// repository serves a small Maven repository from memory.
type repository struct {
	files map[string]string
	block bool
}

func (r *repository) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.block {
		w.Header().Set("Retry-After", "1800")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("use a caching proxy"))
		return
	}
	body, ok := r.files[req.URL.Path]
	if !ok {
		http.NotFound(w, req)
		return
	}
	_, _ = w.Write([]byte(body))
}

func (r *repository) add(group, artifact, version string, deps ...string) {
	var sb strings.Builder
	sb.WriteString("<project><modelVersion>4.0.0</modelVersion><groupId>" + group + "</groupId><artifactId>" + artifact + "</artifactId><version>" + version + "</version><dependencies>")
	for _, d := range deps {
		p := strings.Split(d, ":")
		sb.WriteString("<dependency><groupId>" + p[0] + "</groupId><artifactId>" + p[1] + "</artifactId><version>" + p[2] + "</version></dependency>")
	}
	sb.WriteString("</dependencies></project>")
	base := "/" + strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/" + version + "/" + artifact + "-" + version
	r.files[base+".pom"] = sb.String()
	r.files[base+".jar"] = "jar of " + artifact + " " + version
}

func serve(t *testing.T) (*repository, []string) {
	t.Helper()
	t.Setenv("SMIE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir()) // no Gradle cache to copy from
	r := &repository{files: map[string]string{}}
	r.add("a", "lib", "1.0", "a:shared:1.0")
	r.add("a", "other", "1.0", "a:shared:1.2")
	r.add("a", "shared", "1.0")
	r.add("a", "shared", "1.2")
	r.add("a", "shared", "2.0")
	r.add("a", "testlib", "1.0", "a:shared:2.0")
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return r, []string{srv.URL}
}

func classpath(t *testing.T, res *Resolution, roots []string, test bool) string {
	t.Helper()
	arts, err := res.Classpath(roots, Runtime, nil, test)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range arts {
		out = append(out, a.Coord.Artifact+"-"+a.Coord.Version)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func TestHighestVersionWinsAndTestsRunAgainstIt(t *testing.T) {
	_, repos := serve(t)
	main, test := []string{"a:lib:1.0", "a:other:1.0"}, []string{"a:testlib:1.0"}
	res, err := ResolveWorkspace(t.TempDir(), Request{Main: main, Test: test}, repos, UpdateLock)
	if err != nil {
		t.Fatal(err)
	}
	if got := classpath(t, res, main, false); got != "lib-1.0 other-1.0 shared-1.2" {
		t.Errorf("runtime = %s", got)
	}
	// A test dependency asks for shared 2.0, but the application ships 1.2.
	if got := classpath(t, res, append(main, test...), true); got != "lib-1.0 other-1.0 shared-1.2 testlib-1.0" {
		t.Errorf("test = %s", got)
	}
}

func TestLock(t *testing.T) {
	repo, repos := serve(t)
	dir := t.TempDir()
	req := Request{Main: []string{"a:lib:1.0"}}
	if _, err := ResolveWorkspace(dir, req, repos, RequireLock); !errors.Is(err, ErrStaleLock) {
		t.Fatalf("a missing lock must fail with --locked, got %v", err)
	}
	if _, err := ResolveWorkspace(dir, req, repos, UpdateLock); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "smie.lock"))

	// Another machine: nothing downloaded yet, same lock, same result.
	t.Setenv("SMIE_HOME", t.TempDir())
	res, err := ResolveWorkspace(dir, req, repos, RequireLock)
	if err != nil {
		t.Fatal(err)
	}
	if got := classpath(t, res, req.Main, false); got != "lib-1.0 shared-1.0" {
		t.Errorf("classpath = %s", got)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "smie.lock")); string(after) != string(before) {
		t.Error("reading the lock changed it")
	}
	if _, err := ResolveWorkspace(dir, Request{Main: []string{"a:other:1.0"}}, repos, RequireLock); !errors.Is(err, ErrStaleLock) {
		t.Errorf("changed dependencies must fail with --locked, got %v", err)
	}

	// A published file that changes afterwards is an attack or a broken mirror.
	t.Setenv("SMIE_HOME", t.TempDir())
	repo.files["/a/lib/1.0/lib-1.0.jar"] = "something else"
	res, err = ResolveWorkspace(dir, req, repos, RequireLock)
	if err == nil {
		_, err = res.Classpath(req.Main, Runtime, nil, false)
	}
	if err == nil || !strings.Contains(err.Error(), "smie.lock") {
		t.Errorf("a changed JAR must be refused, got %v", err)
	}
}

func TestRefusalIsReportedAtOnce(t *testing.T) {
	repo, repos := serve(t)
	repo.block = true
	_, err := ResolveWorkspace(t.TempDir(), Request{Main: []string{"a:lib:1.0"}}, repos, UpdateLock)
	if err == nil || !strings.Contains(err.Error(), "refuses downloads for 1800 s: use a caching proxy") {
		t.Fatalf("got %v", err)
	}
}
