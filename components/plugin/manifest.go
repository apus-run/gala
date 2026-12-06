package plugin

import (
	"errors"
	"fmt"
)

// Contribution identifies a resource a plugin will register during installation.
type Contribution struct{ Kind, Name string }

// Declarer describes contributions using the plugin's resolved configuration.
// Declare must be repeatable and side-effect free. Acquire resources in Install.
type Declarer interface {
	Declare() ([]Contribution, error)
}

// Manifest lists plugins in the caller's selection order.
type Manifest []PluginDeclaration

// PluginDeclaration distinguishes a legacy plugin from a declarer with no contributions.
type PluginDeclaration struct {
	Plugin        string
	Declared      bool
	Contributions []Contribution
}

// NormalizeContribution uses the same naming rules as the host's registration path.
type NormalizeContribution func(Contribution) (Contribution, error)

// Inspect collects declarations without installing plugins. All input errors are
// reported together. A nil normalizer preserves the exact spelling of both fields.
func Inspect[H any](normalize NormalizeContribution, ps ...Plugin[H]) (Manifest, error) {
	type origin struct {
		plugin string
		raw    Contribution
	}
	seen := make(map[Contribution]origin)
	names := make(map[string]bool, len(ps))
	out := make(Manifest, 0, len(ps))
	var errs []error
	for i, p := range ps {
		if nilPlugin(p) {
			errs = append(errs, fmt.Errorf("plugin: entry[%d]: nil plugin", i))
			continue
		}
		name := p.Name()
		if names[name] {
			errs = append(errs, fmt.Errorf("plugin: %q selected twice", name))
			continue
		}
		names[name] = true
		d, ok := p.(Declarer)
		entry := PluginDeclaration{Plugin: name, Declared: ok}
		if ok {
			rawItems, err := d.Declare()
			if err != nil {
				errs = append(errs, fmt.Errorf("plugin: %q: declare: %w", name, err))
				continue
			}
			for _, raw := range rawItems {
				key := raw
				if normalize != nil {
					key, err = normalize(raw)
					if err != nil {
						errs = append(errs, fmt.Errorf("plugin: %q: normalize (%q, %q): %w", name, raw.Kind, raw.Name, err))
						continue
					}
				}
				if key.Kind == "" || key.Name == "" {
					errs = append(errs, fmt.Errorf("plugin: %q: empty kind or name in (%q, %q) from (%q, %q)", name, key.Kind, key.Name, raw.Kind, raw.Name))
					continue
				}
				if first, exists := seen[key]; exists {
					errs = append(errs, fmt.Errorf("plugin: duplicate (%q, %q): plugin %q declared (%q, %q), plugin %q declared (%q, %q)", key.Kind, key.Name, first.plugin, first.raw.Kind, first.raw.Name, name, raw.Kind, raw.Name))
					continue
				}
				seen[key] = origin{name, raw}
				entry.Contributions = append(entry.Contributions, key)
			}
		}
		out = append(out, entry)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}
