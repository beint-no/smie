package maven

import (
	"slices"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.2.3", "1.2.4", -1},
		{"2.0.0", "1.9.9", 1},
		{"2.5.20-Beta1", "2.5.0", 1},
		{"1.10.0", "1.2.0", 1},
	}
	for _, tc := range cases {
		got := CompareVersions(tc.a, tc.b)
		if (tc.want == 0 && got != 0) || (tc.want > 0 && got <= 0) || (tc.want < 0 && got >= 0) {
			t.Errorf("CompareVersions(%q, %q) = %d, want sign %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestParseCoord(t *testing.T) {
	c, err := ParseCoord("org.jetbrains.kotlin:kotlin-stdlib:2.1.20")
	if err != nil {
		t.Fatal(err)
	}
	if c.Group != "org.jetbrains.kotlin" || c.Artifact != "kotlin-stdlib" || c.Version != "2.1.20" {
		t.Fatalf("unexpected coord: %+v", c)
	}
	if c.GA() != "org.jetbrains.kotlin:kotlin-stdlib" {
		t.Fatalf("unexpected GA: %s", c.GA())
	}
}

func TestCentralIsReadThroughItsMirrorFirst(t *testing.T) {
	got := sources([]string{"https://repo.example.com/a/", central + "/"})
	if want := []string{"https://repo.example.com/a", centralMirror, central}; !slices.Equal(got, want) {
		t.Errorf("got %v", got)
	}
}
