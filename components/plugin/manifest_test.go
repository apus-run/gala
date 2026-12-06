package plugin_test

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/apus-run/gala/components/plugin"
)

type declaring struct {
	*fake
	items           []plugin.Contribution
	calls, installs int
	err             error
}

type hookHost struct{ installs, hooksRun int }

type hooks []func(*hookHost)

func (hooks) Name() string { return "hooks" }

func (hs hooks) Install(h *hookHost) error {
	h.installs++
	for _, hook := range hs {
		h.hooksRun++
		hook(h)
	}
	return nil
}

func TestNilSlicePluginRegistersAndInstalls(t *testing.T) {
	var hs hooks
	var reg plugin.Registry[*hookHost]
	if err := reg.TryRegister(hs); err != nil {
		t.Fatal(err)
	}
	ps, err := reg.Select("hooks")
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := plugin.Inspect(nil, ps...)
	if err != nil || !reflect.DeepEqual(manifest, plugin.Manifest{{Plugin: "hooks"}}) {
		t.Fatalf("manifest %v, err %v", manifest, err)
	}
	h := new(hookHost)
	if err := plugin.Install(h, ps...); err != nil || h.installs != 1 || h.hooksRun != 0 {
		t.Fatalf("Install calls %d, hooks run %d, err %v", h.installs, h.hooksRun, err)
	}
}

func TestInspectRejectsDuplicatePluginNames(t *testing.T) {
	manifest, err := plugin.Inspect[*host](nil, &fake{name: "legacy"}, &fake{name: "legacy"})
	if manifest != nil || err == nil || !strings.Contains(err.Error(), `"legacy" selected twice`) {
		t.Fatalf("manifest %v, err %v", manifest, err)
	}
}

func TestInspectReportsDuplicatePluginNameAndNil(t *testing.T) {
	ps := []plugin.Plugin[*host]{&fake{name: "legacy"}, &fake{name: "legacy"}, nil}
	manifest, err := plugin.Inspect(nil, ps...)
	if manifest != nil || err == nil || !strings.Contains(err.Error(), `"legacy" selected twice`) || !strings.Contains(err.Error(), "[2]") {
		t.Fatalf("manifest %v, err %v", manifest, err)
	}
}

func (p *declaring) Declare() ([]plugin.Contribution, error) { p.calls++; return p.items, p.err }
func (p *declaring) Install(h *host) error {
	p.installs++
	for _, item := range p.items {
		h.events = append(h.events, item.Name)
	}
	return nil
}

func reports(dailyEnabled bool) *declaring {
	daily := &declaring{fake: &fake{name: "reports"}}
	if dailyEnabled {
		daily.items = []plugin.Contribution{{Kind: "task", Name: "Daily"}}
	}
	return daily
}

func ExampleInspect() {
	reg := registry("legacy")
	reg.Register(reports(true))
	ps, err := reg.Select("reports", "legacy")
	if err != nil {
		panic(err)
	}
	manifest, err := plugin.Inspect(nil, ps...)
	if err != nil {
		panic(err)
	}
	for _, p := range manifest {
		fmt.Println(p.Plugin, p.Declared, p.Contributions)
	}
	// Output:
	// reports true [{task Daily}]
	// legacy false []
}

func TestInspectSnapshotAndLegacyInstall(t *testing.T) {
	overrides := map[string]bool{"daily": true}
	if len(reports(false).items) != 0 {
		t.Fatal("daily should default to disabled")
	}
	daily := reports(overrides["daily"])
	delete(overrides, "daily")
	r := registry("legacy")
	r.Register(daily)
	ps, err := r.Select("reports", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	first, err := plugin.Inspect(nil, ps...)
	if err != nil {
		t.Fatal(err)
	}
	second, err := plugin.Inspect(nil, ps...)
	if err != nil {
		t.Fatal(err)
	}
	want := plugin.Manifest{{Plugin: "reports", Declared: true, Contributions: []plugin.Contribution{{Kind: "task", Name: "Daily"}}}, {Plugin: "legacy"}}
	if !reflect.DeepEqual(first, want) || !reflect.DeepEqual(second, want) || daily.calls != 2 || daily.installs != 0 {
		t.Fatalf("manifests %v %v, declares %d installs %d", first, second, daily.calls, daily.installs)
	}
	first[0].Contributions[0].Name = "changed"
	if !reflect.DeepEqual(second, want) || daily.items[0].Name != "Daily" {
		t.Fatal("manifests alias one another or the plugin")
	}
	h := new(host)
	if err := plugin.Install(h, ps...); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(h.events, []string{"Daily", "legacy"}) || daily.installs != 1 {
		t.Fatalf("installed %v", h.events)
	}
}

func TestInspectReportsAllOriginsAndInvalidInputs(t *testing.T) {
	a := &declaring{fake: &fake{name: "A"}, items: []plugin.Contribution{{Kind: "task", Name: "Daily"}}}
	b := &declaring{fake: &fake{name: "B"}, items: []plugin.Contribution{{Kind: "task", Name: "daily"}, {Kind: "task", Name: " "}, {Kind: "bad", Name: "item"}}}
	badDecl := errors.New("declaration failed")
	badNorm := errors.New("unknown kind")
	c := &declaring{fake: &fake{name: "C"}, err: badDecl}
	normalize := func(key plugin.Contribution) (plugin.Contribution, error) {
		if key.Kind == "bad" {
			return key, badNorm
		}
		key.Name = strings.ToLower(strings.TrimSpace(key.Name))
		return key, nil
	}
	ps := []plugin.Plugin[*host]{nil, (*declaring)(nil), a, b, c}
	out, err := plugin.Inspect(normalize, ps...)
	if out != nil || !errors.Is(err, badDecl) || !errors.Is(err, badNorm) {
		t.Fatalf("out %v, err %v", out, err)
	}
	for _, s := range []string{"[0]", "[1]", `duplicate ("task", "daily")`, `"A" declared ("task", "Daily")`, `"B" declared ("task", "daily")`, "empty kind or name"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("missing %q in %v", s, err)
		}
	}
	if a.installs+b.installs+c.installs != 0 {
		t.Fatal("preflight installed a plugin")
	}
	out, err = plugin.Inspect(nil, ps[2:4]...)
	if err != nil || out[0].Contributions[0].Name != "Daily" || out[1].Contributions[0].Name != "daily" {
		t.Fatalf("raw %v %v", out, err)
	}
	r := registry("legacy", "second")
	before := r.All()
	if err := r.TryRegister(ps[1]); err == nil || !reflect.DeepEqual(r.All(), before) {
		t.Fatalf("typed nil altered registration: %v", err)
	}
}
