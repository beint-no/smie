package maven

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOutdated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/com/example/lib/maven-metadata.xml" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "<metadata><versioning><versions><version>1.0</version><version>1.10</version><version>1.9</version><version>2.0.0-RC1</version><version>2.0.0-M2</version><version>1.11-jvm</version></versions></versioning></metadata>")
	}))
	defer srv.Close()
	r := NewResolver([]string{srv.URL})
	for current, want := range map[string]string{"1.0": "1.11-jvm", "1.11-jvm": "", "2.0.0-M1": "2.0.0-RC1"} {
		got, err := r.Outdated([]Coord{{Group: "com.example", Artifact: "lib", Version: current}})
		if err != nil {
			t.Fatal(err)
		}
		if (want == "") != (len(got) == 0) || (want != "" && got[0].Latest != want) {
			t.Errorf("%s: %+v, want %q", current, got, want)
		}
	}
	if _, err := r.Outdated([]Coord{{Group: "com.example", Artifact: "gone", Version: "1"}}); err == nil {
		t.Error("an unknown library was reported as up to date")
	}
}
