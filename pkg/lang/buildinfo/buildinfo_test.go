package buildinfo_test

import (
	"testing"

	"github.com/apus-run/gala/pkg/lang/buildinfo"
)

func TestBuildFlavor(t *testing.T) {
	want := "development"
	if buildinfo.ReleaseBuild {
		want = "release"
	}
	if buildinfo.BuildFlavor != want {
		t.Fatalf("BuildFlavor = %q, want %q", buildinfo.BuildFlavor, want)
	}
	t.Logf("flavor=%s race=%t test=%t", buildinfo.BuildFlavor, buildinfo.RaceEnabled, buildinfo.TestBuild)
}
