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
