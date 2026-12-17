package wasm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func buildGuest(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "command.wasm")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", path, "./testdata/command")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "GOWORK=off", "CGO_ENABLED=0")
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build guest: %v %s", err, data)
	}
	code, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func runtimeFor(t *testing.T, cfg Config) *Runtime {
	t.Helper()
	r, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return r
}

func TestWASISetupFailureClosesEngine(t *testing.T) {
	ctx := t.Context()
	engine := wazero.NewRuntime(ctx)
	defer engine.Close(ctx)
	// Reserve the WASI namespace to make the next registration fail.
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, engine); err != nil {
		t.Fatal(err)
	}
	wasi := engine.Module(wasi_snapshot_preview1.ModuleName)
	r, err := initializeRuntime(ctx, engine, Config{}, nil)
	if err == nil || r != nil {
		t.Fatalf("duplicate WASI registration returned runtime=%t, err=%v", r != nil, err)
	}
	if !wasi.IsClosed() {
		t.Fatal("initialization failure left the WASI module open")
	}
}

type countingEngine struct {
	wazero.Runtime
	instantiations int
}

func (e *countingEngine) InstantiateModule(ctx context.Context, mod wazero.CompiledModule, cfg wazero.ModuleConfig) (api.Module, error) {
	e.instantiations++
	return e.Runtime.InstantiateModule(ctx, mod, cfg)
}

func TestCancelBetweenCompilationAndInstantiation(t *testing.T) {
	r := runtimeFor(t, Config{})
	engine := &countingEngine{Runtime: r.engine}
	r.engine = engine
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	code := command(false)
	entry, err := r.cache.acquire(ctx, engine, code)
	if err != nil {
		t.Fatal(err)
	}
	defer r.cache.release(entry)
	cancel()
	out, err := r.runCompiled(ctx, cancel, entry.module, json.RawMessage("1"), nil)
	if !errors.Is(err, context.Canceled) || out != nil || engine.instantiations != 0 {
		t.Fatalf("canceled invocation: output=%q err=%v instances=%d", out, err, engine.instantiations)
	}
	// A different caller can still use the compiled module. The empty
	// command runs successfully but produces no JSON result.
	if _, err := r.Run(t.Context(), code, json.RawMessage("1")); !errors.Is(err, ErrProtocol) || engine.instantiations != 1 {
		t.Fatalf("second invocation: err=%v instances=%d", err, engine.instantiations)
	}
}

func TestRealWASI(t *testing.T) {
	code := buildGuest(t)
	r := runtimeFor(t, Config{FetchHosts: []string{"allowed.test"}, MaxOutputBytes: 2048})
	ctx := t.Context()
	if _, err := r.RunWithFetch(ctx, code, json.RawMessage(`"missing"`)); !errors.Is(err, ErrProtocol) {
		t.Fatal(err)
	}
	if _, err := r.RunWithFetch(ctx, code, json.RawMessage(`"fetch"`)); !errors.Is(err, ErrFetch) {
		t.Fatalf("guard should reject blocked host: %v", err)
	}
	for _, tc := range []struct {
		input, want string
		err         error
	}{
		{`"env"`, "true", nil},
		{"{\"v\":42}\n", `{"v":42}`, nil},
		{`"exit"`, "", ErrExecution}, {`"extra"`, "", ErrProtocol}, {`"noisy"`, "", ErrLimit}, {`"large"`, "", ErrLimit},
		{"bad", "", ErrProtocol},
	} {
		got, err := r.Run(ctx, code, json.RawMessage(tc.input))
		if !errors.Is(err, tc.err) || string(got) != tc.want {
			t.Fatalf("%s -> %q %v", tc.input, got, err)
		}
	}
	t.Run("loop timeout", func(t *testing.T) {
		deadline, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := r.Run(deadline, code, json.RawMessage(`"loop"`))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
	t.Run("permissions are per call", func(t *testing.T) {
		var count atomic.Int32
		r.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.Method != "GET" || req.URL.Host != "one.test" || req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" {
				t.Error("invalid outbound request")
			}
			count.Add(1)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString("ok"))}, nil
		})
		const plain = `{"type":"host_fetch","url":"https://one.test/data"}`
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				got, err := r.Run(t.Context(), code, json.RawMessage(plain))
				if err != nil || string(got) != plain {
					t.Errorf("offline: %s %v", got, err)
				}
			})
			wg.Go(func() {
				got, err := r.RunWithFetch(t.Context(), code, json.RawMessage(`"fetch"`))
				if err != nil || string(got) != `{"type":"fetch_result","status":200,"body":"b2s="}` {
					t.Errorf("fetch: %s %v", got, err)
				}
			})
		}
		wg.Wait()
		if count.Load() != 3 || len(r.cache.entries) != 1 {
			t.Fatal("unexpected fetch or compile count", count.Load())
		}
	})
	t.Run("shutdown during fetch", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		r.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			close(entered)
			<-req.Context().Done()
			<-release
			return nil, req.Context().Err()
		})
		done := make(chan error, 1)
		go func() { _, err := r.RunWithFetch(t.Context(), code, json.RawMessage(`"fetch"`)); done <- err }()
		select {
		case <-entered:
		case err := <-done:
			t.Fatal(err)
		case <-time.After(5 * time.Second):
			t.Fatal("no request")
		}
		deadline, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := r.Close(deadline); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if _, err := r.Run(ctx, code, json.RawMessage("1")); !errors.Is(err, ErrClosed) {
			t.Fatal(err)
		}
		unblock()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := r.Close(ctx); err != nil || len(r.cache.entries) != 0 {
			t.Fatal(err)
		}
	})
}

func TestInvalidModules(t *testing.T) {
	for _, cfg := range []Config{{MemoryLimitPages: 65537}, {Timeout: -1}, {CacheSize: -1}, {FetchHosts: []string{""}}} {
		if _, err := New(t.Context(), cfg); err == nil {
			t.Fatal("invalid config")
		}
	}
	r := runtimeFor(t, Config{})
	if _, err := r.RunWithFetch(t.Context(), nil, nil); !errors.Is(err, ErrFetch) {
		t.Fatal(err)
	}
	for _, code := range [][]byte{nil, []byte("\x00asm\x01\x00\x00\x00")} {
		if _, err := r.Run(t.Context(), code, json.RawMessage("1")); !errors.Is(err, ErrModule) {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Run(ctx, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := New(ctx, Config{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
