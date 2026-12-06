package scope_test

import (
	"context"
	"fmt"

	"github.com/apus-run/gala/pkg/scope"
)

func ExampleOnceFor() {
	lookup := scope.OnceFor(func(_ context.Context, id int) (string, error) {
		fmt.Println("query", id)
		return "Ada", nil
	})

	request := scope.New(context.Background())
	lookup(request, 42)
	lookup(request, 42)
	lookup(scope.New(request), 42)
	// Output:
	// query 42
	// query 42
}
