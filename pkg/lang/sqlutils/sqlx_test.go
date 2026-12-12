package sqlutil

import (
	"reflect"
	"testing"
)

type User struct {
	ID   int
	Name string
	Age  int
}

func TestDriverValue_VariousTypes(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "int",
			run: func(t *testing.T) {
				x := 42
				v := DriverValue(x)
				got, err := v.Value()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(got, x) {
					t.Fatalf("got %v (%T), want %v (%T)", got, got, x, x)
				}
			},
		},
		{
			name: "string",
			run: func(t *testing.T) {
				s := "hello"
				v := DriverValue(s)
				got, err := v.Value()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(got, s) {
					t.Fatalf("got %v (%T), want %v (%T)", got, got, s, s)
				}
			},
		},
		{
			name: "struct",
			run: func(t *testing.T) {
				u := User{ID: 1, Name: "Alice", Age: 30}
				v := DriverValue(u)
				got, err := v.Value()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(got, u) {
					t.Fatalf("got %#v, want %#v", got, u)
				}
			},
		},
		{
			name: "map",
			run: func(t *testing.T) {
				m := map[string]string{"a": "b"}
				v := DriverValue(m)
				got, err := v.Value()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(got, m) {
					t.Fatalf("got %#v, want %#v", got, m)
				}
			},
		},
		{
			name: "slice",
			run: func(t *testing.T) {
				slice := []int{1, 2, 3}
				v := DriverValue(slice)
				got, err := v.Value()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(got, slice) {
					t.Fatalf("got %#v, want %#v", got, slice)
				}
			},
		},
		{
			name: "pointer",
			run: func(t *testing.T) {
				u := &User{ID: 2, Name: "Bob", Age: 25}
				v := DriverValue(u)
				got, err := v.Value()
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != u {
					t.Fatalf("got %p, want %p", got, u)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}
