package worker

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// PackageBootJar creates a Spring Boot 4.x executable fat JAR in pure Go (~150ms).
func PackageBootJar(
	outJar string,
	appTitle string,
	appVersion string,
	sbVersion string,
	mainClass string,
	loaderToolsJar string,
	springComponentsFile string,
	appJar string,
	libJars []string,
) error {
	if err := os.MkdirAll(filepath.Dir(outJar), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", outJar, time.Now().UnixNano())
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	fixedTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	seen := make(map[string]bool)

	cleanup := func(err error) error {
		zw.Close()
		f.Close()
		os.Remove(tmp)
		return err
	}

	// 1. Write MANIFEST.MF
	manifest := fmt.Sprintf("Manifest-Version: 1.0\r\n"+
		"Main-Class: org.springframework.boot.loader.launch.JarLauncher\r\n"+
		"Start-Class: %s\r\n"+
		"Spring-Boot-Version: %s\r\n"+
		"Spring-Boot-Classes: BOOT-INF/classes/\r\n"+
		"Spring-Boot-Lib: BOOT-INF/lib/\r\n"+
		"Spring-Boot-Classpath-Index: BOOT-INF/classpath.idx\r\n"+
		"Build-Jdk-Spec: 27\r\n"+
		"Enable-Native-Access: ALL-UNNAMED\r\n"+
		"Implementation-Title: %s\r\n"+
		"Implementation-Version: %s\r\n\r\n",
		mainClass, sbVersion, appTitle, appVersion)
	seen["META-INF/MANIFEST.MF"] = true
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "META-INF/MANIFEST.MF", Method: zip.Deflate, Modified: fixedTime})
	if err != nil {
		return cleanup(err)
	}
	if _, err := w.Write([]byte(manifest)); err != nil {
		return cleanup(err)
	}

	// 2. Unpack META-INF/loader/spring-boot-loader.jar from spring-boot-loader-tools into root of BootJar
	if err := embedSpringBootLoader(zw, loaderToolsJar, seen, fixedTime); err != nil {
		return cleanup(err)
	}

	// 2b. Write required Spring Boot directory entries (JarLauncher requires BOOT-INF/classes/ directory entry!)
	for _, dirEntry := range []string{"BOOT-INF/", "BOOT-INF/classes/", "BOOT-INF/lib/"} {
		seen[dirEntry] = true
		if _, err := zw.CreateHeader(&zip.FileHeader{Name: dirEntry, Method: zip.Store, Modified: fixedTime}); err != nil {
			return cleanup(err)
		}
	}

	// 3. Copy appJar entries into BOOT-INF/classes/
	if appJar != "" {
		zr, err := zip.OpenReader(appJar)
		if err != nil {
			return cleanup(err)
		}
		for _, zf := range zr.File {
			if zf.FileInfo().IsDir() || zf.Name == "META-INF/MANIFEST.MF" {
				continue
			}
			dest := "BOOT-INF/classes/" + zf.Name
			if seen[dest] {
				continue
			}
			seen[dest] = true
			rc, err := zf.Open()
			if err != nil {
				zr.Close()
				return cleanup(err)
			}
			ew, err := zw.CreateHeader(&zip.FileHeader{Name: dest, Method: zip.Deflate, Modified: fixedTime})
			if err != nil {
				rc.Close()
				zr.Close()
				return cleanup(err)
			}
			_, copyErr := io.Copy(ew, rc)
			rc.Close()
			if copyErr != nil {
				zr.Close()
				return cleanup(copyErr)
			}
		}
		zr.Close()
	}

	// 4. Write BOOT-INF/classes/META-INF/spring.components if present
	if springComponentsFile != "" {
		if data, err := os.ReadFile(springComponentsFile); err == nil {
			dest := "BOOT-INF/classes/META-INF/spring.components"
			if !seen[dest] {
				seen[dest] = true
				ew, err := zw.CreateHeader(&zip.FileHeader{Name: dest, Method: zip.Deflate, Modified: fixedTime})
				if err != nil {
					return cleanup(err)
				}
				if _, err := ew.Write(data); err != nil {
					return cleanup(err)
				}
			}
		}
	}

	// 5. Store all runtime dependency JARs in BOOT-INF/lib/ (MUST be zip.Store uncompressed for Spring Boot JarLauncher!)
	sortedLibs := append([]string{}, libJars...)
	sort.Strings(sortedLibs)
	var idxBuf strings.Builder
	usedNames := make(map[string]int)

	for _, libPath := range sortedLibs {
		if libPath == "" || libPath == appJar {
			continue
		}
		base := filepath.Base(libPath)
		if count := usedNames[base]; count > 0 {
			ext := filepath.Ext(base)
			base = fmt.Sprintf("%s-%d%s", strings.TrimSuffix(base, ext), count, ext)
		}
		usedNames[filepath.Base(libPath)]++

		entryName := "BOOT-INF/lib/" + base
		if seen[entryName] {
			continue
		}
		seen[entryName] = true
		idxBuf.WriteString(fmt.Sprintf("- %q\n", entryName))

		in, err := os.Open(libPath)
		if err != nil {
			return cleanup(err)
		}
		ew, err := zw.CreateHeader(&zip.FileHeader{
			Name:     entryName,
			Method:   zip.Store,
			Modified: fixedTime,
		})
		if err != nil {
			in.Close()
			return cleanup(err)
		}
		_, copyErr := io.Copy(ew, in)
		in.Close()
		if copyErr != nil {
			return cleanup(copyErr)
		}
	}

	// 6. Write BOOT-INF/classpath.idx
	ew, err := zw.CreateHeader(&zip.FileHeader{Name: "BOOT-INF/classpath.idx", Method: zip.Deflate, Modified: fixedTime})
	if err != nil {
		return cleanup(err)
	}
	if _, err := ew.Write([]byte(idxBuf.String())); err != nil {
		return cleanup(err)
	}

	if err := zw.Close(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, outJar)
}

// PackageLayeredDist creates a fast, zero-extraction layered JVM distribution
// (dependencies/lib/, modules/lib/, application/application.jar with MANIFEST Class-Path)
// ready for Docker COPY layers, jdeps, jlink, and direct `java -jar application.jar`.
// Uses parallel APFS CoW clones and skips work completely when distKey already matches.
func PackageLayeredDist(
	distDir string,
	distKey string,
	appTitle string,
	appVersion string,
	mainClass string,
	springComponentsFile string,
	appJar string,
	projectLibJars []string,
	externalLibJars []string,
	copyFn func(src, dst string) error,
) error {
	appJarOut := filepath.Join(distDir, "application", "application.jar")
	keyStamp := filepath.Join(distDir, ".dist.key")
	if distKey != "" {
		if prev, err := os.ReadFile(keyStamp); err == nil && string(prev) == distKey {
			if _, err := os.Stat(appJarOut); err == nil {
				return nil
			}
		}
	}

	depsLibDir := filepath.Join(distDir, "dependencies", "lib")
	modsLibDir := filepath.Join(distDir, "modules", "lib")
	appDir := filepath.Join(distDir, "application")

	_ = os.RemoveAll(distDir)
	for _, d := range []string{depsLibDir, modsLibDir, appDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	type copyTask struct {
		src string
		dst string
	}
	usedNames := make(map[string]int)
	var cpEntries []string
	var tasks []copyTask

	planLib := func(srcPath, targetDir string) {
		if srcPath == "" || srcPath == appJar {
			return
		}
		base := filepath.Base(srcPath)
		if count := usedNames[base]; count > 0 {
			ext := filepath.Ext(base)
			base = fmt.Sprintf("%s-%d%s", strings.TrimSuffix(base, ext), count, ext)
		}
		usedNames[filepath.Base(srcPath)]++
		tasks = append(tasks, copyTask{src: srcPath, dst: filepath.Join(targetDir, base)})
		cpEntries = append(cpEntries, "lib/"+base)
	}

	sortedProj := append([]string{}, projectLibJars...)
	sort.Strings(sortedProj)
	for _, j := range sortedProj {
		planLib(j, modsLibDir)
	}

	sortedExt := append([]string{}, externalLibJars...)
	sort.Strings(sortedExt)
	for _, j := range sortedExt {
		planLib(j, depsLibDir)
	}

	// Copy/clone all JARs in parallel (APFS clonefile on macOS / hardlinks on Linux)
	if len(tasks) > 0 {
		var (
			wg       sync.WaitGroup
			mu       sync.Mutex
			firstErr error
		)
		sem := make(chan struct{}, 8)
		for _, t := range tasks {
			wg.Add(1)
			go func(ct copyTask) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if err := copyFn(ct.src, ct.dst); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
			}(t)
		}
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
	}

	// Build thin application/application.jar with standard JVM MANIFEST Class-Path
	outJar := appJarOut
	f, err := os.Create(outJar)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	fixedTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	seen := make(map[string]bool)

	var mf strings.Builder
	mf.WriteString("Manifest-Version: 1.0\r\n")
	mf.WriteString("Main-Class: " + mainClass + "\r\n")
	mf.WriteString("Enable-Native-Access: ALL-UNNAMED\r\n")
	mf.WriteString("Implementation-Title: " + appTitle + "\r\n")
	mf.WriteString("Implementation-Version: " + appVersion + "\r\n")
	if len(cpEntries) > 0 {
		writeWrappedManifestHeader(&mf, "Class-Path", strings.Join(cpEntries, " "))
	}
	mf.WriteString("\r\n")

	seen["META-INF/MANIFEST.MF"] = true
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "META-INF/MANIFEST.MF", Method: zip.Deflate, Modified: fixedTime})
	if err != nil {
		zw.Close()
		f.Close()
		return err
	}
	if _, err := w.Write([]byte(mf.String())); err != nil {
		zw.Close()
		f.Close()
		return err
	}

	if appJar != "" {
		zr, err := zip.OpenReader(appJar)
		if err != nil {
			zw.Close()
			f.Close()
			return err
		}
		for _, zf := range zr.File {
			if zf.FileInfo().IsDir() || zf.Name == "META-INF/MANIFEST.MF" {
				continue
			}
			if seen[zf.Name] {
				continue
			}
			seen[zf.Name] = true
			rc, err := zf.Open()
			if err != nil {
				zr.Close()
				zw.Close()
				f.Close()
				return err
			}
			ew, err := zw.CreateHeader(&zip.FileHeader{Name: zf.Name, Method: zip.Store, Modified: fixedTime})
			if err != nil {
				rc.Close()
				zr.Close()
				zw.Close()
				f.Close()
				return err
			}
			_, copyErr := io.Copy(ew, rc)
			rc.Close()
			if copyErr != nil {
				zr.Close()
				zw.Close()
				f.Close()
				return copyErr
			}
		}
		zr.Close()
	}

	if springComponentsFile != "" {
		if data, err := os.ReadFile(springComponentsFile); err == nil {
			const scName = "META-INF/spring.components"
			if !seen[scName] {
				seen[scName] = true
				ew, err := zw.CreateHeader(&zip.FileHeader{Name: scName, Method: zip.Deflate, Modified: fixedTime})
				if err == nil {
					_, _ = ew.Write(data)
				}
			}
		}
	}

	if err := zw.Close(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if distKey != "" {
		_ = os.WriteFile(keyStamp, []byte(distKey), 0o644)
	}
	return nil
}

func writeWrappedManifestHeader(sb *strings.Builder, name, value string) {
	line := name + ": " + value
	for len(line) > 70 {
		sb.WriteString(line[:70])
		sb.WriteString("\r\n ")
		line = line[70:]
	}
	sb.WriteString(line)
	sb.WriteString("\r\n")
}

func embedSpringBootLoader(zw *zip.Writer, loaderToolsJar string, seen map[string]bool, fixedTime time.Time) error {
	outer, err := zip.OpenReader(loaderToolsJar)
	if err != nil {
		return fmt.Errorf("open spring-boot-loader-tools jar: %w", err)
	}
	defer outer.Close()

	var innerBytes []byte
	for _, f := range outer.File {
		if f.Name == "META-INF/loader/spring-boot-loader.jar" {
			rc, err := f.Open()
			if err != nil {
				return err
			}
			innerBytes, err = io.ReadAll(rc)
			rc.Close()
			if err != nil {
				return err
			}
			break
		}
	}
	if len(innerBytes) == 0 {
		return fmt.Errorf("META-INF/loader/spring-boot-loader.jar not found in %s", loaderToolsJar)
	}

	inner, err := zip.NewReader(bytes.NewReader(innerBytes), int64(len(innerBytes)))
	if err != nil {
		return err
	}
	for _, f := range inner.File {
		if f.FileInfo().IsDir() || strings.HasPrefix(f.Name, "META-INF/") {
			continue
		}
		if seen[f.Name] {
			continue
		}
		seen[f.Name] = true
		rc, err := f.Open()
		if err != nil {
			return err
		}
		ew, err := zw.CreateHeader(&zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: fixedTime})
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(ew, rc)
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	return nil
}

// ManifestValue reads one main attribute of a JAR's manifest, or "" when it is absent.
func ManifestValue(jar, name string) (string, error) {
	zr, err := zip.OpenReader(jar)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", jar, err)
	}
	defer zr.Close()
	f, err := zr.Open("META-INF/MANIFEST.MF")
	if err != nil {
		return "", nil
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n ", "")
	for line := range strings.Lines(text) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && strings.EqualFold(k, name) {
			return strings.TrimSpace(v), nil
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	return "", nil
}
