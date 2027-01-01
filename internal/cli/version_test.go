package cli

import (
	"testing"

	"github.com/beint-no/smie/internal/config"
)

// Smie and its libraries are released together, from one tag.
func TestLibrariesHaveTheVersionOfSmie(t *testing.T) {
	for _, library := range []string{"vev", "thim", "riss", "pgway"} {
		proj, err := config.Load("../../" + library)
		if err != nil {
			t.Fatal(err)
		}
		if proj.Version != Version {
			t.Errorf("%s has version %s, Smie has %s: run make version", library, proj.Version, Version)
		}
	}
}
