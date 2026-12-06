package main

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/plugin"
)

type testPlugin struct {
	name    string
	install func(*App) error
}

func (p testPlugin) Name() string         { return p.name }
func (p testPlugin) Install(a *App) error { return p.install(a) }

func TestRunCleansUpAfterCanceledInstall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		installErr, cleanupErr := errors.New("install"), errors.New("cleanup")
		var events []string
		var stop time.Time
		var reg plugin.Registry[*App]
		for _, name := range []string{"config", "db", "http"} {
			reg.Register(testPlugin{name, func(a *App) error {
				events = append(events, "install "+name)
				a.Life.AfterStop(func(cleanup context.Context) error {
					events = append(events, "close "+name)
					if name == "db" {
						d, ok := cleanup.Deadline()
						if ctx.Err() != context.Canceled || cleanup.Err() != nil || !ok || !d.Equal(stop.Add(5*time.Second)) {
							t.Errorf("startup=%v cleanup=%v deadline=%v", ctx.Err(), cleanup.Err(), d)
						}
						return cleanupErr
					}
					return nil
				})
				if name == "db" {
					stop = time.Now()
					cancel()
					return installErr
				}
				return nil
			}})
		}
		err := run(ctx, &reg)
		if !errors.Is(err, installErr) || !errors.Is(err, cleanupErr) ||
			!slices.Equal(events, []string{"install config", "install db", "close db", "close config"}) {
			t.Fatalf("events %v, err %v", events, err)
		}
	})
}

type failingDeclaration struct {
	testPlugin
	err error
}

func (p failingDeclaration) Declare() ([]plugin.Contribution, error) { return nil, p.err }

func TestRunRejectsDeclarationBeforeFirstInstall(t *testing.T) {
	errDeclaration := errors.New("invalid HTTP routes")
	var reg plugin.Registry[*App]
	install := func(*App) error { t.Fatal("installed a plugin after preflight failed"); return nil }
	reg.Register(testPlugin{"config", install})
	reg.Register(testPlugin{"db", install})
	reg.Register(failingDeclaration{testPlugin{"http", install}, errDeclaration})
	if err := run(t.Context(), &reg); !errors.Is(err, errDeclaration) {
		t.Fatalf("preflight error %v", err)
	}
}
