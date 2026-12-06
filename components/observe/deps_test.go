package observe_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestSignalModuleDependencies(t *testing.T) {
	const root = "github.com/apus-run/gala/components/observe"
	const lazy = "github.com/apus-run/gala/pkg/lazy"
	t.Setenv("GOWORK", "off")
	for _, tc := range []struct {
		dir  string
		want []string
	}{
		{".", []string{root}},
		{"metrics", []string{root + "/metrics", lazy}},
		{"tracing", []string{root + "/tracing", lazy}},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			cmd := exec.Command("go", "list", "-mod=readonly", "-m", "-f", "{{.Path}}", "all")
			cmd.Dir = tc.dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("go list -m all: %v\n%s", err, out)
			}
			if got, want := strings.TrimSpace(string(out)), strings.Join(tc.want, "\n"); got != want {
				t.Errorf("module graph =\n%s\nwant:\n%s", got, want)
			}
		})
	}
}
