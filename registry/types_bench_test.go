package registry

import "testing"

func BenchmarkServiceInstanceEqual_OneEndpoint(b *testing.B) {
	a := &ServiceInstance{
		ID:        "1",
		Name:      "svc",
		Version:   "v1",
		Metadata:  map[string]string{"env": "prod"},
		Endpoints: []string{"http://127.0.0.1:8080"},
	}
	c := a.Clone()
	b.ReportAllocs()
	for b.Loop() {
		_ = a.Equal(c)
	}
}

func BenchmarkServiceInstanceEqual_TwoEndpointsSwapped(b *testing.B) {
	a := &ServiceInstance{
		ID:        "1",
		Name:      "svc",
		Version:   "v1",
		Metadata:  map[string]string{"env": "prod"},
		Endpoints: []string{"http://127.0.0.1:8080", "grpc://127.0.0.1:9090"},
	}
	c := &ServiceInstance{
		ID:        "1",
		Name:      "svc",
		Version:   "v1",
		Metadata:  map[string]string{"env": "prod"},
		Endpoints: []string{"grpc://127.0.0.1:9090", "http://127.0.0.1:8080"},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = a.Equal(c)
	}
}
