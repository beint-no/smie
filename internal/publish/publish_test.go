package publish

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/graph"
	"github.com/beint-no/smie/internal/testkit"
)

func unzip(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		// Maven Central reads JARs as a stream and rejects these: nothing before the data says where it ends.
		if f.Method == zip.Store && f.Flags&0x8 != 0 {
			t.Errorf("%s is uncompressed and has its size after the data", f.Name)
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = string(b)
	}
	return out
}

func library(t *testing.T, core string) *config.Project {
	t.Helper()
	testkit.Home(t)
	dir := t.TempDir()
	testkit.Write(t, dir, map[string]string{
		"LICENSE":   "the licence",
		"extra.txt": "extra",
		"smie.toml": `[workspace]
name = "shop"
group = "com.example"
version = "1.2.3"
modules = ["core", "web", "inside"]

[publish]
modules = ["core", "web"]
name = "Shop"
description = "A shop"
url = "https://github.com/example/shop"
`,
		"core/smie.toml": core,
		"core/src/main/java/com/example/Core.java": "package com.example;\n/** Core. */\npublic class Core { }\n",
		"web/smie.toml":                                "api_deps = [\":core\"]\n",
		"web/src/main/java/com/example/Web.java":       "package com.example;\n/** Web. */\npublic class Web extends Core { }\n",
		"inside/src/main/java/com/example/Inside.java": "package com.example;\nclass Inside { }\n",
	})
	proj, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return proj
}

func TestArtifacts(t *testing.T) {
	proj := library(t, "[resource_paths]\n\"../extra.txt\" = \"META-INF/extra.txt\"\n\n[publish.source_paths]\n\"../extra.txt\" = \"native/extra.txt\"\n")
	build, err := graph.Build(proj, graph.BuildOptions{})
	if err != nil || !build.OK {
		t.Fatalf("build: %v %+v", err, build)
	}
	artifacts, err := Artifacts(proj, build)
	if err != nil {
		t.Fatal(err)
	}
	if len(artifacts) != 2 {
		t.Fatalf("published %d modules", len(artifacts))
	}
	core := artifacts[0]
	jar := unzip(t, core.Files[".jar"])
	if jar["META-INF/LICENSE"] != "the licence" || jar["META-INF/extra.txt"] != "extra" || jar["com/example/Core.class"] == "" {
		t.Errorf("JAR has %v", jar)
	}
	if !strings.Contains(jar["META-INF/MANIFEST.MF"], "Implementation-Version: 1.2.3") {
		t.Errorf("manifest: %s", jar["META-INF/MANIFEST.MF"])
	}
	if src := unzip(t, core.Files["-sources.jar"]); src["com/example/Core.java"] == "" || src["native/extra.txt"] != "extra" {
		t.Errorf("sources JAR has %v", src)
	}
	if doc := unzip(t, core.Files["-javadoc.jar"]); doc["com/example/Core.html"] == "" {
		t.Error("no Javadoc for Core")
	}
	pom := string(artifacts[1].Files[".pom"])
	for _, want := range []string{"<name>Shop web</name>", "<artifactId>core</artifactId>\n      <version>1.2.3</version>\n      <scope>compile</scope>", "scm:git:ssh://git@github.com/example/shop.git", "<name>Apache-2.0</name>"} {
		if !strings.Contains(pom, want) {
			t.Errorf("POM misses %s:\n%s", want, pom)
		}
	}
}

func TestPublishedModuleCannotNeedAnUnpublishedOne(t *testing.T) {
	proj := library(t, "deps = [\":inside\"]\n")
	if _, err := Artifacts(proj, &graph.BuildResult{}); err == nil || !strings.Contains(err.Error(), "inside") {
		t.Errorf("got %v", err)
	}
}

func TestSignAndUpload(t *testing.T) {
	if _, err := exec.LookPath("gpg"); err != nil {
		t.Skip("needs gpg")
	}
	// GnuPG's agent refuses long socket paths, which t.TempDir() has on macOS.
	home, err := os.MkdirTemp("/tmp", "gpg-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	defer func() { _ = exec.Command("gpgconf", "--homedir", home, "--kill", "gpg-agent").Run() }()
	gpg := func(args ...string) []byte {
		cmd := exec.Command("gpg", append([]string{"--homedir", home, "--batch", "--quiet", "--pinentry-mode", "loopback", "--passphrase", "secret"}, args...)...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("gpg %v: %v", args, err)
		}
		return out
	}
	gpg("--quick-generate-key", "test@example.com", "ed25519", "sign")
	for name, key := range map[string]string{
		"armored": string(gpg("--armor", "--export-secret-keys")),
		"base64":  base64.StdEncoding.EncodeToString(gpg("--export-secret-keys")),
	} {
		k, err := NewKey(key, "secret")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sig, err := k.Sign([]byte("data"))
		k.Close()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		testkit.Write(t, home, map[string]string{"data": "data", "data.asc": string(sig)})
		gpg("--verify", filepath.Join(home, "data.asc"), filepath.Join(home, "data"))
		if _, err := os.Stat(k.home); !os.IsNotExist(err) {
			t.Error("the key was left on disk")
		}
	}

	states := []string{"PENDING", "PUBLISHING", "PUBLISHED"}
	uploads, final := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+base64.StdEncoding.EncodeToString([]byte("me:pw")) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/upload":
			uploads++
			f, _, err := r.FormFile("bundle")
			if err != nil || r.URL.Query().Get("publishingType") != "AUTOMATIC" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			b, _ := io.ReadAll(f)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "id-"+string(b))
		case "/status":
			state := states[0]
			if len(states) > 1 {
				states = states[1:]
			}
			if final != "" {
				state = final
			}
			_, _ = io.WriteString(w, `{"deploymentState":"`+state+`","errors":{"a":["no signature"]}}`)
		}
	}))
	defer srv.Close()
	oldURL, oldInterval := centralURL, pollInterval
	defer func() { centralURL, pollInterval = oldURL, oldInterval }()
	centralURL, pollInterval = srv.URL, time.Millisecond
	bundle := filepath.Join(t.TempDir(), "b.zip")
	testkit.Write(t, filepath.Dir(bundle), map[string]string{"b.zip": "zip"})
	var log []string
	say := func(s string) { log = append(log, s) }
	if err := Upload(bundle, "shop", Credentials{User: "me", Password: "pw"}, say); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(log, ","); got != "Uploaded as deployment id-zip,pending,publishing,published" {
		t.Errorf("log %s", got)
	}
	if err := Upload(bundle, "shop", Credentials{User: "me", Password: "wrong"}, say); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("wrong password: %v", err)
	}
	final = "FAILED"
	if err := Upload(bundle, "shop", Credentials{User: "me", Password: "pw"}, say); err == nil || !strings.Contains(err.Error(), "no signature") {
		t.Errorf("failed deployment: %v", err)
	}
	if uploads != 2 {
		t.Errorf("%d uploads arrived", uploads)
	}
}
