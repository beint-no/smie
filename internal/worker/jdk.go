package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
)

// JDK is the Java installation all compilation, tests and applications use.
type JDK struct {
	Home    string
	Version string
	ID      string // identifies the exact build of the JDK
}

func (j JDK) Tool(name string) string { return filepath.Join(j.Home, "bin", name) }

// FindJDK returns the JDK in JAVA_HOME, or the one behind `java` on the PATH, and requires the supported version.
var FindJDK = sync.OnceValues(func() (JDK, error) {
	home := os.Getenv("JAVA_HOME")
	if home == "" {
		home = homeFromPath()
	}
	if home == "" {
		return JDK{}, fmt.Errorf("JDK %s not found: set JAVA_HOME or put java on the PATH", config.JVMTarget)
	}
	release, err := os.ReadFile(filepath.Join(home, "release"))
	if err != nil {
		return JDK{}, fmt.Errorf("%s is not a JDK: %w", home, err)
	}
	m := regexp.MustCompile(`(?m)^JAVA_VERSION="([^"]+)"`).FindSubmatch(release)
	if m == nil {
		return JDK{}, fmt.Errorf("%s/release does not name a Java version", home)
	}
	version := string(m[1])
	if major, _, _ := strings.Cut(strings.SplitN(version, "-", 2)[0], "."); major != config.JVMTarget {
		return JDK{}, fmt.Errorf("JDK %s is required, but %s is JDK %s", config.JVMTarget, home, version)
	}
	sum := sha256.Sum256(release)
	return JDK{Home: home, Version: version, ID: hex.EncodeToString(sum[:8])}, nil
})

func homeFromPath() string {
	java, err := exec.LookPath("java")
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(java); err == nil {
		home := filepath.Dir(filepath.Dir(real))
		if _, err := os.Stat(filepath.Join(home, "release")); err == nil {
			return home
		}
	}
	// On macOS /usr/bin/java is a launcher that finds the JDK itself.
	out, _ := exec.Command(java, "-XshowSettings:properties", "-version").CombinedOutput()
	for line := range strings.Lines(string(out)) {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "java.home" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// shortRunDir replaces SMIE_HOME/run when that is too long for a socket.
func shortRunDir() string {
	sum := sha256.Sum256([]byte(maven.SmieHome()))
	return fmt.Sprintf("/tmp/smie-%d-%s", os.Getuid(), hex.EncodeToString(sum[:4]))
}

var workerSources = map[string]string{
	"SmieWorker.java":            smieWorkerJava,
	"SmieIncremental.java":       smieIncrementalJava,
	"SmieBytecodeTools.java":     smieBytecodeToolsJava,
	"SmieCallGraphVerifier.java": smieCallGraphVerifierJava,
	"SmieThimChecks.java":        smieThimChecksJava,
	"SmieAnalyzer.java":          smieAnalyzerJava,
}

// CodeID identifies the worker's own code.
func CodeID() string { return sourcesHash(workerSources, "") }

func sourcesHash(sources map[string]string, extra string) string {
	h := sha256.New()
	for _, name := range sortedNames(sources) {
		fmt.Fprintf(h, "%s\x00%s\x00", name, sources[name])
	}
	h.Write([]byte(extra))
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// compileTool compiles Java sources that ship with Smie, once, and returns the class directory.
func compileTool(name string, sources map[string]string, classpath string) (string, error) {
	jdk, err := FindJDK()
	if err != nil {
		return "", err
	}
	root := filepath.Join(maven.SmieHome(), "tools")
	dst := filepath.Join(root, name+"-"+sourcesHash(sources, classpath+jdk.ID))
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(root, ".tmp-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	classes := filepath.Join(tmp, "classes")
	args := []string{"--release", config.JVMTarget, "-nowarn", "-d", classes}
	if classpath != "" {
		args = append(args, "-cp", classpath)
	}
	for _, file := range sortedNames(sources) {
		path := filepath.Join(tmp, file)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(sources[file]), 0o644)); err != nil {
			return "", err
		}
		args = append(args, path)
	}
	if out, err := exec.Command(jdk.Tool("javac"), args...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("compile %s: %w\n%s", name, err, out)
	}
	if err := os.Rename(classes, dst); err != nil {
		if _, statErr := os.Stat(dst); statErr != nil {
			return "", err
		}
	}
	return dst, nil
}

// CompileTool is compileTool for the checks that ship their own Java code.
func CompileTool(name string, sources map[string]string, classpath []string) (string, error) {
	return compileTool(name, sources, strings.Join(classpath, string(os.PathListSeparator)))
}

func sortedNames(m map[string]string) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
