package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A build that fails halfway leaves a generated directory with new content. Going back to the old sources must bring
// the old content back.
func TestDirectoryIsRestoredAfterInterruptedBuild(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	work := t.TempDir()
	out := filepath.Join(work, "gen")
	oldKey, newKey := Key("old"), Key("new")

	tmp := filepath.Join(work, "tmp1")
	write(t, filepath.Join(tmp, "A.kt"), "old")
	if err := s.Publish(oldKey, tmp, out, false); err != nil {
		t.Fatal(err)
	}
	if err := ResetDir(out); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(out, "B.kt"), "half")

	if s.GetDir(newKey, out) {
		t.Fatal("unknown key reported as a hit")
	}
	if !s.GetDir(oldKey, out) {
		t.Fatal("miss")
	}
	if read(t, filepath.Join(out, "A.kt")) != "old" {
		t.Fatal("wrong content")
	}
	if _, err := os.Stat(filepath.Join(out, "B.kt")); err == nil {
		t.Fatal("a file of the interrupted build is still there")
	}
}

func TestDeletedOutputIsRestored(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	jar := write(t, filepath.Join(t.TempDir(), "m.jar"), "content")
	key := Key("m")
	if err := s.PutJar(key, "m", jar, "abi", nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := os.Remove(jar); err != nil {
			t.Fatal(err)
		}
		if abi, ok := s.GetJar(key, jar); !ok || abi != "abi" || read(t, jar) != "content" {
			t.Fatal("not restored")
		}
	}
}

// A warm hit leaves a stamp next to the JAR. Packaging an edit replaces only the JAR.
func TestJarIsRestoredAfterRevertingAnEdit(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	dir := t.TempDir()
	jar := write(t, filepath.Join(dir, "app.jar"), "old")
	key := Key("old")
	if err := s.PutJar(key, "app", jar, "abi", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.GetJar(key, jar); !ok {
		t.Fatal("miss")
	}
	for _, edit := range []string{"new", "two"} {
		if err := os.Rename(write(t, filepath.Join(dir, "tmp"), edit), jar); err != nil {
			t.Fatal(err)
		}
		if _, ok := s.GetJar(key, jar); !ok || read(t, jar) != "old" {
			t.Fatalf("reverting %q left the wrong JAR", edit)
		}
	}
}

// Rebuilding must replace a file in the worktree and never write through to the cached copy, which on Linux can be the
// same inode.
func TestOverwritingOutputLeavesCacheAlone(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	src := write(t, filepath.Join(t.TempDir(), "a"), "one")
	key := Key("k")
	if err := s.PutBlob(key, src); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "b")
	if !s.GetBlob(key, dst) {
		t.Fatal("miss")
	}
	if err := Copy(write(t, filepath.Join(t.TempDir(), "c"), "two"), dst); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "d")
	if !s.GetBlob(key, other) || read(t, other) != "one" {
		t.Fatal("the cache changed")
	}
	if !s.GetBlob(key, dst) || read(t, dst) != "one" {
		t.Fatal("the overwritten blob was not restored")
	}
}

func TestHardLinkDoesNotInvalidateFileStamp(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	dir := t.TempDir()
	key := Key("blob")
	dst := filepath.Join(dir, "out")
	if err := s.PutBlob(key, write(t, filepath.Join(dir, "src"), "one")); err != nil {
		t.Fatal(err)
	}
	if !s.GetBlob(key, dst) {
		t.Fatal("miss")
	}
	// A second worktree can link the same file. The next hit should leave the first stamp alone.
	past := time.Unix(1, 0)
	if err := os.Chtimes(stampPath(dst), past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(dst, filepath.Join(dir, "other")); err != nil {
		t.Fatal(err)
	}
	if !s.GetBlob(key, dst) {
		t.Fatal("miss")
	}
	if info, err := os.Stat(stampPath(dst)); err != nil || !info.ModTime().Equal(past) {
		t.Fatal("unchanged output was copied again")
	}
}

func TestStatCacheSeesEditsThatKeepTimeAndSize(t *testing.T) {
	root := t.TempDir()
	f := write(t, filepath.Join(root, "a.kt"), "aaaa")
	when := time.Now().Add(-time.Hour)
	if err := os.Chtimes(f, when, when); err != nil {
		t.Fatal(err)
	}
	sc := LoadStatCache(root)
	before, err := sc.HashFile(f)
	if err != nil {
		t.Fatal(err)
	}
	sc.Save()
	time.Sleep(5 * time.Millisecond)
	write(t, f, "bbbb")
	if err := os.Chtimes(f, when, when); err != nil {
		t.Fatal(err)
	}
	if err := sc.CheckUnchanged([]string{f}); err == nil {
		t.Error("an edit during the build was not noticed")
	}
	after, err := LoadStatCache(root).HashFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Error("an edited file kept its hash")
	}
}

func TestStatCacheSurvivesDamage(t *testing.T) {
	root := t.TempDir()
	f := write(t, filepath.Join(root, "a.kt"), "content")
	sc := LoadStatCache(root)
	want, _ := sc.HashFile(f)
	sc.Save()
	if got := LoadStatCache(root); len(got.entries) != 1 || got.entries[f] != sc.entries[f] {
		t.Fatalf("not read back: %+v", got.entries)
	}
	bin := filepath.Join(root, ".smie", "statcache.bin")
	data := []byte(read(t, bin))
	data[len(data)-5] ^= 0xff
	write(t, bin, string(data))
	if got, _ := LoadStatCache(root).HashFile(f); got != want {
		t.Error("a damaged file was believed")
	}
}

func TestDirectoryChangeDuringBuild(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "q", "a.sql"), "select 1")
	sc := LoadStatCache(root)
	dir := filepath.Join(root, "q")
	if _, err := sc.HashDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := sc.CheckUnchanged(nil, dir); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "b.sql"), "select 2")
	if sc.CheckUnchanged(nil, dir) == nil {
		t.Error("a new file was not noticed")
	}
}

func TestGCKeepsWhatIsUsed(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	src := write(t, filepath.Join(t.TempDir(), "a"), "data")
	old, recent := Key("old"), Key("recent")
	for _, k := range []string{old, recent} {
		if err := s.PutBlob(k, src); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-100 * time.Hour)
	for _, k := range []string{old, recent} {
		if err := os.Chtimes(s.entry(k), past, past); err != nil {
			t.Fatal(err)
		}
	}
	if !s.GetBlob(recent, filepath.Join(t.TempDir(), "x")) {
		t.Fatal("miss")
	}
	res, err := s.GC(1, 0, false) // far below the size of both
	if err != nil || res.RemovedEntries != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if s.hit(old) || !s.hit(recent) {
		t.Error("removed the wrong entry")
	}
}

// Another worktree can read an entry while a build without a cache writes it again.
func TestOverwrittenEntryIsNeverMissing(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	key := Key("m")
	src := [2]string{write(t, filepath.Join(t.TempDir(), "a"), "one"), write(t, filepath.Join(t.TempDir(), "b"), "two")}
	if err := s.PutJar(key, "m", src[0], "abi", nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for i := range 300 {
			if err := s.Overwrite(true).PutJar(key, "m", src[(i+1)%2], "abi", nil); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for {
		if b, err := os.ReadFile(s.JarPath(key)); err != nil || (string(b) != "one" && string(b) != "two") {
			t.Fatalf("%q %v", b, err)
		}
		select {
		case err := <-done:
			if err != nil || read(t, s.JarPath(key)) != "one" {
				t.Fatalf("the last build did not win: %v", err)
			}
			return
		default:
		}
	}
}
