package gala

import (
	"context"
	"errors"
	"io"
	nethttp "net/http"
	"net/url"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/registry"
	"github.com/apus-run/gala/server/grpc"
	galahttp "github.com/apus-run/gala/server/http"
)

var _ registry.Registry = (*mockRegistry)(nil)

type mockRegistry struct {
	mux     sync.Mutex
	service map[string]*registry.ServiceInstance
}

func newMockRegistry() *mockRegistry {
	return &mockRegistry{
		service: make(map[string]*registry.ServiceInstance),
	}
}

func (mr *mockRegistry) Register(ctx context.Context, ins *registry.ServiceInstance) error {
	if ins == nil || ins.ID == "" {
		return errors.New("no service id")
	}
	mr.mux.Lock()
	defer mr.mux.Unlock()
	mr.service[ins.ID] = ins
	return nil
}

func (mr *mockRegistry) Deregister(ctx context.Context, ins *registry.ServiceInstance) error {
	mr.mux.Lock()
	defer mr.mux.Unlock()

	if mr.service[ins.ID] == nil {
		return errors.New("deregister service not found")
	}
	delete(mr.service, ins.ID)
	return nil
}

func (mr *mockRegistry) ListServices(ctx context.Context, name string) ([]registry.ServiceInstance, error) {
	mr.mux.Lock()
	defer mr.mux.Unlock()

	res := make([]registry.ServiceInstance, 0, len(mr.service))
	for _, v := range mr.service {
		if v.Name == name {
			res = append(res, *v)
		}
	}
	return res, nil
}

func (mr *mockRegistry) Close() error {
	return nil
}

// Subscribe is a mock implementation to satisfy the registry.Registry interface.
func (mr *mockRegistry) Subscribe(serviceName string) <-chan registry.Event {
	ch := make(chan registry.Event)
	go func() {
		defer close(ch)
		// No events are sent in the mock.
	}()
	return ch
}

func TestApp(t *testing.T) {
	hs := galahttp.NewServer()
	gs := grpc.NewServer()
	app := New(
		WithName("van"),
		WithVersion("v1.0.0"),
		WithServers(hs, gs),
		BeforeStart(func(_ context.Context) error {
			t.Log("BeforeStart...")
			return nil
		}),
		BeforeStop(func(_ context.Context) error {
			t.Log("BeforeStop...")
			return nil
		}),
		AfterStart(func(_ context.Context) error {
			t.Log("AfterStart...")
			return nil
		}),
		AfterStop(func(_ context.Context) error {
			t.Log("AfterStop...")
			return nil
		}),
		WithRegistry(newMockRegistry()),
	)
	time.AfterFunc(5*time.Second, func() {
		_ = app.Stop()
	})
	if err := app.Run(); err != nil {
		t.Fatal(err)
	}
}

func TestApp_ID(t *testing.T) {
	v := "123"
	o := New(WithID(v))
	if !reflect.DeepEqual(v, o.ID()) {
		t.Fatalf("o.ID():%s is not equal to v:%s", o.ID(), v)
	}
}

func TestApp_Name(t *testing.T) {
	v := "123"
	o := New(WithName(v))
	if !reflect.DeepEqual(v, o.Name()) {
		t.Fatalf("o.Name():%s is not equal to v:%s", o.Name(), v)
	}
}

func TestApp_Version(t *testing.T) {
	v := "123"
	o := New(WithVersion(v))
	if !reflect.DeepEqual(v, o.Version()) {
		t.Fatalf("o.Version():%s is not equal to v:%s", o.Version(), v)
	}
}

func TestApp_Metadata(t *testing.T) {
	v := map[string]string{
		"a": "1",
		"b": "2",
	}
	o := New(WithMetadata(v))
	if !reflect.DeepEqual(v, o.Metadata()) {
		t.Fatalf("o.Metadata():%s is not equal to v:%s", o.Metadata(), v)
	}
}

func TestApp_Endpoint(t *testing.T) {
	v := []string{"https://van.dev", "localhost"}
	var endpoints []*url.URL
	for _, urlStr := range v {
		if endpoint, err := url.Parse(urlStr); err != nil {
			t.Errorf("invalid endpoint:%v", urlStr)
		} else {
			endpoints = append(endpoints, endpoint)
		}
	}
	o := New(WithEndpoint(endpoints...))
	if instance, err := o.registryService(); err != nil {
		t.Error("build instance failed")
	} else {
		o.instance = instance
	}
	if !reflect.DeepEqual(o.Endpoint(), v) {
		t.Errorf("Endpoint() = %v, want %v", o.Endpoint(), v)
	}
}

func TestApp_registryService(t *testing.T) {
	want := struct {
		id        string
		name      string
		version   string
		metadata  map[string]string
		endpoints []string
	}{
		id:      "1",
		name:    "van",
		version: "v1.0.0",
		metadata: map[string]string{
			"a": "1",
			"b": "2",
		},
		endpoints: []string{"https://van.dev", "localhost"},
	}
	var endpoints []*url.URL
	for _, urlStr := range want.endpoints {
		if endpoint, err := url.Parse(urlStr); err != nil {
			t.Errorf("invalid endpoint:%v", urlStr)
		} else {
			endpoints = append(endpoints, endpoint)
		}
	}
	app := New(
		WithID(want.id),
		WithName(want.name),
		WithVersion(want.version),
		WithMetadata(want.metadata),
		WithEndpoint(endpoints...),
	)
	if got, err := app.registryService(); err != nil {
		t.Error("build got failed")
	} else {
		if got.ID != want.id {
			t.Errorf("ID() = %v, want %v", got.ID, want.id)
		}
		if got.Name != want.name {
			t.Errorf("Name() = %v, want %v", got.Name, want.name)
		}
		if got.Version != want.version {
			t.Errorf("Version() = %v, want %v", got.Version, want.version)
		}
		if !reflect.DeepEqual(got.Endpoints, want.endpoints) {
			t.Errorf("Endpoint() = %v, want %v", got.Endpoints, want.endpoints)
		}
		if !reflect.DeepEqual(got.Metadata, want.metadata) {
			t.Errorf("Metadata() = %v, want %v", got.Metadata, want.metadata)
		}
	}
}

func TestApp_Context(t *testing.T) {
	type fields struct {
		id       string
		version  string
		name     string
		instance *registry.ServiceInstance
		metadata map[string]string
		want     struct {
			id       string
			version  string
			name     string
			endpoint []string
			metadata map[string]string
		}
	}
	tests := []fields{
		{
			id:       "1",
			name:     "van-v1",
			instance: &registry.ServiceInstance{Endpoints: []string{"https://van.dev", "localhost"}},
			metadata: map[string]string{},
			version:  "v1",
			want: struct {
				id       string
				version  string
				name     string
				endpoint []string
				metadata map[string]string
			}{
				id: "1", version: "v1", name: "van-v1", endpoint: []string{"https://van.dev", "localhost"},
				metadata: map[string]string{},
			},
		},
		{
			id:       "2",
			name:     "van-v2",
			instance: &registry.ServiceInstance{Endpoints: []string{"test"}},
			metadata: map[string]string{"van": "github.com/apus-run/van"},
			version:  "v2",
			want: struct {
				id       string
				version  string
				name     string
				endpoint []string
				metadata map[string]string
			}{
				id: "2", version: "v2", name: "van-v2", endpoint: []string{"test"},
				metadata: map[string]string{"van": "github.com/apus-run/van"},
			},
		},
		{
			id:       "3",
			name:     "van-v3",
			instance: nil,
			metadata: make(map[string]string),
			version:  "v3",
			want: struct {
				id       string
				version  string
				name     string
				endpoint []string
				metadata map[string]string
			}{
				id: "3", version: "v3", name: "van-v3", endpoint: nil,
				metadata: map[string]string{},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &Service{
				opts:     &Options{id: tt.id, name: tt.name, metadata: tt.metadata, version: tt.version},
				ctx:      t.Context(),
				cancel:   nil,
				instance: tt.instance,
			}

			ctx := ServiceContextKey.NewContext(t.Context(), a)

			if got, ok := ServiceContextKey.FromContext(ctx); ok {
				if got.ID() != tt.want.id {
					t.Errorf("ID() = %v, want %v", got.ID(), tt.want.id)
				}
				if got.Name() != tt.want.name {
					t.Errorf("Name() = %v, want %v", got.Name(), tt.want.name)
				}
				if got.Version() != tt.want.version {
					t.Errorf("Version() = %v, want %v", got.Version(), tt.want.version)
				}
				if !reflect.DeepEqual(got.Endpoint(), tt.want.endpoint) {
					t.Errorf("Endpoint() = %v, want %v", got.Endpoint(), tt.want.endpoint)
				}
				if !reflect.DeepEqual(got.Metadata(), tt.want.metadata) {
					t.Errorf("Metadata() = %v, want %v", got.Metadata(), tt.want.metadata)
				}
			} else {
				t.Errorf("ok() = %v, want %v", ok, true)
			}
		})
	}
}

func Test_App_Service(t *testing.T) {
	mux := nethttp.NewServeMux()
	mux.HandleFunc("GET /hello", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write([]byte("hello world"))
	})

	srv := galahttp.NewServer(
		galahttp.WithAddress(":0"),
		galahttp.WithHandler(mux),
	)
	endpoint, err := srv.Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	service := New(
		WithName("gin-http"),
		WithServers(srv),
	)

	runErr := make(chan error, 1)
	go func() {
		runErr <- service.Run()
	}()
	t.Cleanup(func() {
		_ = service.Stop()
	})

	client := &nethttp.Client{Timeout: time.Second}
	req, err := nethttp.NewRequestWithContext(t.Context(), nethttp.MethodGet, endpoint.String()+"/hello", nethttp.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	var resp *nethttp.Response
	for deadline := time.Now().Add(time.Second); ; {
		resp, err = client.Do(req)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(body), "hello world"; got != want {
		t.Fatalf("GET /hello body = %q, want %q", got, want)
	}

	if err := service.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("service did not stop")
	}
}
