package worker

import (
	"archive/zip"
	"io"
	"strings"
)

// jarWriter writes an entry for every directory, as the jar tool does. Class loaders find a directory in a JAR only
// through its entry, and lookups such as Spring's "classpath*:quiz_data/*.json" find no files without one.
type jarWriter struct {
	*zip.Writer
	dirs map[string]bool
}

func newJarWriter(w io.Writer) *jarWriter {
	return &jarWriter{Writer: zip.NewWriter(w), dirs: map[string]bool{}}
}

func (j *jarWriter) CreateHeader(h *zip.FileHeader) (io.Writer, error) {
	for i, c := range h.Name {
		if c != '/' {
			continue
		}
		dir := h.Name[:i+1]
		if j.dirs[dir] {
			continue
		}
		j.dirs[dir] = true
		if _, err := j.Writer.CreateHeader(&zip.FileHeader{Name: dir, Method: zip.Store, Modified: h.Modified}); err != nil {
			return nil, err
		}
	}
	if strings.HasSuffix(h.Name, "/") {
		return io.Discard, nil
	}
	return j.Writer.CreateHeader(h)
}
