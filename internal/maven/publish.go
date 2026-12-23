package maven

import (
	"archive/zip"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/beint-no/smie/internal/config"
)

type PublishArtifact struct {
	Module  *config.Module
	JarPath string
}

// PublishLocal publishes compiled modules (JAR + sources JAR + POM + checksums) to both
// ~/.m2/repository and ~/.smie/repo for immediate local consumption.
func PublishLocal(proj *config.Project, items []PublishArtifact, artifacts map[string]*ResolvedArtifact) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	destRoots := []string{
		filepath.Join(home, ".m2", "repository"),
		filepath.Join(SmieHome(), "repo"),
	}

	var published []string
	for _, it := range items {
		coord := Coord{Group: proj.Group, Artifact: artifactIDForModule(proj, it.Module), Version: proj.Version}
		pomBytes := generatePOM(proj, it.Module, coord, artifacts)

		tmpSources, err := os.CreateTemp("", "smie-sources-*.jar")
		if err != nil {
			return nil, err
		}
		srcJarPath := tmpSources.Name()
		tmpSources.Close()
		defer os.Remove(srcJarPath)
		if err := buildSourcesJar(it.Module, srcJarPath); err != nil {
			return nil, err
		}

		jarBytes, err := os.ReadFile(it.JarPath)
		if err != nil {
			return nil, err
		}
		srcBytes, err := os.ReadFile(srcJarPath)
		if err != nil {
			return nil, err
		}

		for _, root := range destRoots {
			if err := writeRepoArtifact(root, coord, "", "jar", jarBytes); err != nil {
				return nil, err
			}
			if err := writeRepoArtifact(root, coord, "sources", "jar", srcBytes); err != nil {
				return nil, err
			}
			if err := writeRepoArtifact(root, coord, "", "pom", pomBytes); err != nil {
				return nil, err
			}
		}
		published = append(published, coord.String())
	}
	return published, nil
}

// CreateCentralBundle creates a Maven Central Portal upload bundle ZIP containing
// JAR + sources JAR + javadoc JAR + POM + MD5/SHA1/SHA256/SHA512 (+ optional GPG .asc signatures).
func CreateCentralBundle(proj *config.Project, items []PublishArtifact, artifacts map[string]*ResolvedArtifact, outZip string, signGPG bool) error {
	if err := os.MkdirAll(filepath.Dir(outZip), 0o755); err != nil {
		return err
	}
	f, err := os.Create(outZip)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	fixedTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	addWithChecksums := func(relPath string, data []byte) error {
		writeEntry := func(name string, content []byte) error {
			w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: fixedTime})
			if err != nil {
				return err
			}
			_, err = w.Write(content)
			return err
		}
		if err := writeEntry(relPath, data); err != nil {
			return err
		}
		m := md5.Sum(data)
		s1 := sha1.Sum(data)
		s256 := sha256.Sum256(data)
		s512 := sha512.Sum512(data)
		for _, pair := range []struct {
			ext string
			val string
		}{
			{".md5", hex.EncodeToString(m[:])},
			{".sha1", hex.EncodeToString(s1[:])},
			{".sha256", hex.EncodeToString(s256[:])},
			{".sha512", hex.EncodeToString(s512[:])},
		} {
			if err := writeEntry(relPath+pair.ext, []byte(pair.val)); err != nil {
				return err
			}
		}
		if signGPG {
			sig, err := gpgDetachSign(data)
			if err != nil {
				return fmt.Errorf("gpg sign %s: %w", relPath, err)
			}
			if err := writeEntry(relPath+".asc", sig); err != nil {
				return err
			}
		}
		return nil
	}

	emptyJavadoc, err := buildEmptyJavadocJar()
	if err != nil {
		zw.Close()
		f.Close()
		return err
	}

	for _, it := range items {
		coord := Coord{Group: proj.Group, Artifact: artifactIDForModule(proj, it.Module), Version: proj.Version}
		pomBytes := generatePOM(proj, it.Module, coord, artifacts)

		jarBytes, err := os.ReadFile(it.JarPath)
		if err != nil {
			zw.Close()
			f.Close()
			return err
		}
		tmpSrc, err := os.CreateTemp("", "smie-bundle-src-*.jar")
		if err != nil {
			zw.Close()
			f.Close()
			return err
		}
		srcPath := tmpSrc.Name()
		tmpSrc.Close()
		if err := buildSourcesJar(it.Module, srcPath); err != nil {
			os.Remove(srcPath)
			zw.Close()
			f.Close()
			return err
		}
		srcBytes, err := os.ReadFile(srcPath)
		os.Remove(srcPath)
		if err != nil {
			zw.Close()
			f.Close()
			return err
		}

		basePath := strings.ReplaceAll(coord.Group, ".", "/") + "/" + coord.Artifact + "/" + coord.Version + "/" + coord.Artifact + "-" + coord.Version
		if err := addWithChecksums(basePath+".jar", jarBytes); err != nil {
			zw.Close()
			f.Close()
			return err
		}
		if err := addWithChecksums(basePath+"-sources.jar", srcBytes); err != nil {
			zw.Close()
			f.Close()
			return err
		}
		if err := addWithChecksums(basePath+"-javadoc.jar", emptyJavadoc); err != nil {
			zw.Close()
			f.Close()
			return err
		}
		if err := addWithChecksums(basePath+".pom", pomBytes); err != nil {
			zw.Close()
			f.Close()
			return err
		}
	}

	if err := zw.Close(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func artifactIDForModule(proj *config.Project, m *config.Module) string {
	if len(proj.ModuleOrder) == 1 {
		return proj.Name
	}
	return strings.ReplaceAll(m.ID, ":", "-")
}

func writeRepoArtifact(repoRoot string, c Coord, classifier, ext string, data []byte) error {
	groupPath := strings.ReplaceAll(c.Group, ".", "/")
	fileName := fmt.Sprintf("%s-%s.%s", c.Artifact, c.Version, ext)
	if classifier != "" {
		fileName = fmt.Sprintf("%s-%s-%s.%s", c.Artifact, c.Version, classifier, ext)
	}
	fullPath := filepath.Join(repoRoot, filepath.FromSlash(groupPath), c.Artifact, c.Version, fileName)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		return err
	}
	s256 := sha256.Sum256(data)
	_ = os.WriteFile(fullPath+".sha256", []byte(hex.EncodeToString(s256[:])), 0o644)
	return nil
}

func generatePOM(proj *config.Project, m *config.Module, coord Coord, artifacts map[string]*ResolvedArtifact) []byte {
	pub := m.Publish
	if pub == nil {
		pub = proj.Publish
	}
	name := coord.Artifact
	desc := coord.Artifact
	url := ""
	licName := "Apache-2.0"
	licURL := "https://www.apache.org/licenses/LICENSE-2.0.txt"
	scmURL := ""
	devName := ""
	devEmail := ""
	if pub != nil {
		if pub.Name != "" {
			name = pub.Name
		}
		if pub.Description != "" {
			desc = pub.Description
		}
		url = pub.URL
		if pub.License != "" {
			licName = pub.License
		}
		if pub.LicenseURL != "" {
			licURL = pub.LicenseURL
		}
		scmURL = pub.SCMURL
		devName = pub.DeveloperName
		devEmail = pub.DeveloperEmail
	}

	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	sb.WriteString(`<project xmlns="http://maven.apache.org/POM/4.0.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:schemaLocation="http://maven.apache.org/POM/4.0.0 https://maven.apache.org/xsd/maven-4.0.0.xsd">` + "\n")
	sb.WriteString("  <modelVersion>4.0.0</modelVersion>\n")
	sb.WriteString("  <groupId>" + xmlEsc(coord.Group) + "</groupId>\n")
	sb.WriteString("  <artifactId>" + xmlEsc(coord.Artifact) + "</artifactId>\n")
	sb.WriteString("  <version>" + xmlEsc(coord.Version) + "</version>\n")
	sb.WriteString("  <name>" + xmlEsc(name) + "</name>\n")
	sb.WriteString("  <description>" + xmlEsc(desc) + "</description>\n")
	if url != "" {
		sb.WriteString("  <url>" + xmlEsc(url) + "</url>\n")
	}
	sb.WriteString("  <licenses>\n    <license>\n      <name>" + xmlEsc(licName) + "</name>\n      <url>" + xmlEsc(licURL) + "</url>\n    </license>\n  </licenses>\n")
	if devName != "" || devEmail != "" {
		sb.WriteString("  <developers>\n    <developer>\n")
		if devName != "" {
			sb.WriteString("      <name>" + xmlEsc(devName) + "</name>\n")
		}
		if devEmail != "" {
			sb.WriteString("      <email>" + xmlEsc(devEmail) + "</email>\n")
		}
		sb.WriteString("    </developer>\n  </developers>\n")
	}
	if scmURL != "" {
		sb.WriteString("  <scm>\n    <url>" + xmlEsc(scmURL) + "</url>\n  </scm>\n")
	}

	type pomDep struct {
		g, a, v, scope string
	}
	var deps []pomDep
	seen := make(map[string]bool)
	addDep := func(g, a, v, scope string) {
		k := g + ":" + a
		if seen[k] || v == "" {
			return
		}
		seen[k] = true
		deps = append(deps, pomDep{g: g, a: a, v: v, scope: scope})
	}

	apiSet := make(map[string]bool)
	for _, p := range m.ProjectAPIDeps {
		apiSet[p] = true
	}
	for _, p := range m.ProjectDeps {
		scope := "runtime"
		if apiSet[p] {
			scope = "compile"
		}
		if pm, ok := proj.Modules[p]; ok {
			addDep(proj.Group, artifactIDForModule(proj, pm), proj.Version, scope)
		}
	}
	for _, p := range m.RuntimeProjectDeps {
		if pm, ok := proj.Modules[p]; ok {
			addDep(proj.Group, artifactIDForModule(proj, pm), proj.Version, "runtime")
		}
	}

	mvnAPISet := make(map[string]bool)
	for _, raw := range m.MavenAPIDeps {
		if c, err := ParseCoord(raw); err == nil {
			mvnAPISet[c.GA()] = true
		}
	}
	addMaven := func(raw, defaultScope string) {
		c, err := ParseCoord(raw)
		if err != nil {
			return
		}
		ver := c.Version
		if ver == "" {
			if art, ok := artifacts[c.GA()]; ok {
				ver = art.Coord.Version
			}
		}
		scope := defaultScope
		if mvnAPISet[c.GA()] {
			scope = "compile"
		}
		addDep(c.Group, c.Artifact, ver, scope)
	}
	for _, raw := range m.MavenAPIDeps {
		addMaven(raw, "compile")
	}
	for _, raw := range m.MavenDeps {
		addMaven(raw, "runtime")
	}
	for _, raw := range m.RuntimeOnlyMaven {
		addMaven(raw, "runtime")
	}

	if len(deps) > 0 {
		sort.Slice(deps, func(i, j int) bool {
			if deps[i].g != deps[j].g {
				return deps[i].g < deps[j].g
			}
			return deps[i].a < deps[j].a
		})
		sb.WriteString("  <dependencies>\n")
		for _, d := range deps {
			sb.WriteString("    <dependency>\n")
			sb.WriteString("      <groupId>" + xmlEsc(d.g) + "</groupId>\n")
			sb.WriteString("      <artifactId>" + xmlEsc(d.a) + "</artifactId>\n")
			sb.WriteString("      <version>" + xmlEsc(d.v) + "</version>\n")
			sb.WriteString("      <scope>" + d.scope + "</scope>\n")
			sb.WriteString("    </dependency>\n")
		}
		sb.WriteString("  </dependencies>\n")
	}

	sb.WriteString("</project>\n")
	return []byte(sb.String())
}

func xmlEsc(s string) string {
	var sb strings.Builder
	_ = xml.EscapeText(&sb, []byte(s))
	return sb.String()
}

func buildSourcesJar(m *config.Module, outPath string) error {
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	fixedTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	seen := make(map[string]bool)
	for _, sd := range m.SrcDirs {
		root := filepath.Join(m.Dir, sd)
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		var files []string
		_ = filepath.WalkDir(root, func(p string, de os.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return err
			}
			files = append(files, p)
			return nil
		})
		sort.Strings(files)
		for _, p := range files {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				continue
			}
			name := filepath.ToSlash(rel)
			if seen[name] {
				continue
			}
			seen[name] = true
			w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: fixedTime})
			if err != nil {
				zw.Close()
				f.Close()
				return err
			}
			in, err := os.Open(p)
			if err != nil {
				zw.Close()
				f.Close()
				return err
			}
			_, copyErr := io.Copy(w, in)
			in.Close()
			if copyErr != nil {
				zw.Close()
				f.Close()
				return copyErr
			}
		}
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func buildEmptyJavadocJar() ([]byte, error) {
	tmp, err := os.CreateTemp("", "smie-javadoc-*.jar")
	if err != nil {
		return nil, err
	}
	path := tmp.Name()
	tmp.Close()
	defer os.Remove(path)
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("META-INF/MANIFEST.MF")
	if err == nil {
		_, _ = w.Write([]byte("Manifest-Version: 1.0\nCreated-By: smie\n"))
	}
	_ = zw.Close()
	_ = f.Close()
	return os.ReadFile(path)
}

func gpgDetachSign(data []byte) ([]byte, error) {
	cmd := exec.Command("gpg", "--batch", "--yes", "--armor", "--detach-sign")
	cmd.Stdin = strings.NewReader(string(data))
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return out, nil
}
