package mem

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeepCopy(t *testing.T) {
	type line struct {
		Price   *int
		Options []string
	}
	type order struct {
		ID     int
		Line   *line
		Labels map[string]string
	}
	src := order{ID: 42, Line: &line{Price: new(99), Options: []string{"red"}}, Labels: map[string]string{"status": "open"}}
	var dst order
	require.NoError(t, DeepCopy(&src, &dst))
	require.Equal(t, src, dst)
	require.NotSame(t, src.Line, dst.Line)
	*dst.Line.Price = 0
	dst.Line.Options[0] = "blue"
	dst.Labels["status"] = "closed"
	require.Equal(t, 99, *src.Line.Price)
	require.Equal(t, "red", src.Line.Options[0])
	require.Equal(t, "open", src.Labels["status"])
}

func TestDeepCopyRejectsInvalidData(t *testing.T) {
	dst := 42
	if err := DeepCopy(make(chan int), &dst); err == nil {
		t.Fatal("expected encoding error for channel")
	}
	if err := DeepCopy("text", &dst); err == nil {
		t.Fatal("expected decoding error for incompatible type")
	}
	if dst != 42 {
		t.Fatalf("changed destination after failure: %d", dst)
	}
}
