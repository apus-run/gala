package examples_test

import (
	"os/exec"
	"strings"
	"testing"
)

// 在共享的示例模块里，每个组件仍只导入自己需要的信号，订单领域只依赖标准库。
func TestDependencyIsolation(t *testing.T) {
	const gala = "github.com/apus-run/gala/"
	const observe = gala + "components/observe/"
	const examples = observe + "examples/"
	t.Setenv("GOWORK", "off")
	for _, tc := range []struct{ pkg, signal string }{
		{"cache", "metrics"},
		{"mq", "tracing"},
		{"http/metricshttp", "metrics"},
		{"http/tracinghttp", "tracing"},
		{"grpc/metricsgrpc", "metrics"},
		{"grpc/tracinggrpc", "tracing"},
		{"http/order", ""},
	} {
		t.Run(tc.pkg, func(t *testing.T) {
			cmd := exec.Command("go", "list", "-mod=readonly", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "./"+tc.pkg)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("go list: %v\n%s", err, out)
			}
			for _, dep := range strings.Fields(string(out)) {
				if dep == examples+tc.pkg {
					continue
				}
				if tc.signal != "" && (dep == observe+tc.signal || dep == gala+"pkg/lazy" || strings.HasPrefix(dep, examples)) {
					continue
				}
				if strings.HasPrefix(tc.pkg, "grpc/") && !strings.HasPrefix(dep, gala) {
					continue // gRPC 拦截器依赖协议库。
				}
				t.Errorf("%s imports %s", tc.pkg, dep)
			}
		})
	}
}
