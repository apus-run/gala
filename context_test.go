package gala

import (
	"context"
	"slices"
	"testing"

	"github.com/apus-run/gala/pkg/ctxkey"
	"github.com/apus-run/gala/server"
)

func TestLegacyRequestMetadataAPI(t *testing.T) {
	var key *ctxkey.ContextKey[RequestMetadata] = RequestMetadataKey
	var merge func(context.Context, RequestMetadata) context.Context = WithRequestMetadata

	ctx := key.NewContext(t.Context(), RequestMetadata{"tenant": "one"})
	ctx = WithRequestMetadataValue(ctx, "single", "two")
	ctx = WithRequestMetadataValues(ctx, "tag", "red", "blue")
	ctx = merge(ctx, RequestMetadata{"single": "three"})

	md, ok := key.FromContext(ctx)
	if !ok || md["tenant"] != "one" || md["single"] != "three" || md["tag"] != "red" {
		t.Fatalf("legacy metadata = %v, present = %v", md, ok)
	}
	if got := server.GetRequestMetadataValues(ctx, "tag"); !slices.Equal(got, []string{"red", "blue"}) {
		t.Fatalf("multi-value metadata = %v", got)
	}
	if got := GetRequestMetadataValues(key.NewContext(ctx, md.Clone()), "tag"); !slices.Equal(got, []string{"red"}) {
		t.Fatalf("legacy replacement values = %v, want [red]", got)
	}
}

func TestRequestMetadataRoundTrip(t *testing.T) {
	ctx := WithRequestMetadataLists(context.Background(), RequestMetadataLists{HeaderTraceID: {"t-1"}})
	md, ok := RequestMetadataFromContext(ctx)
	if !ok || !slices.Equal(md[HeaderTraceID], []string{"t-1"}) {
		t.Fatalf("round-trip failed: ok=%v md=%v", ok, md)
	}
	if _, ok := RequestMetadataFromContext(context.Background()); ok {
		t.Fatal("expected no metadata on a bare context")
	}
}

func TestWithRequestMetadataDeepCopies(t *testing.T) {
	src := RequestMetadataLists{HeaderUserID: {"u-1"}}
	ctx := WithRequestMetadataLists(context.Background(), src)
	src[HeaderUserID][0] = "mutated" // isolate caller mutations | 隔离调用方的修改

	if got := GetRequestMetadata(ctx, HeaderUserID); got != "u-1" {
		t.Fatalf("got %q, want u-1 (context value was not deep-copied)", got)
	}
}

func TestGetRequestMetadata(t *testing.T) {
	ctx := WithRequestMetadataLists(context.Background(), RequestMetadataLists{HeaderUserID: {"u-1"}})
	if got := GetRequestMetadata(ctx, HeaderUserID); got != "u-1" {
		t.Fatalf("got %q, want u-1", got)
	}
	if got := GetRequestMetadata(ctx, "missing"); got != "" {
		t.Fatalf("got %q, want empty for missing key", got)
	}
	if got := GetRequestMetadata(context.Background(), HeaderUserID); got != "" {
		t.Fatalf("got %q, want empty when no metadata present", got)
	}
}

func TestWithRequestMetadataValuesIsCopyOnWrite(t *testing.T) {
	base := WithRequestMetadataLists(context.Background(), RequestMetadataLists{HeaderTraceID: {"t-1"}})
	derived := WithRequestMetadataValues(base, HeaderUserID, "u-1")

	// The parent retains its values. 父上下文保留原值。
	if _, ok := mustMD(t, base)[HeaderUserID]; ok {
		t.Fatal("WithRequestMetadataValues mutated the parent context")
	}
	// The child carries both keys. 子上下文包含两个键。
	d := mustMD(t, derived)
	if !slices.Equal(d[HeaderTraceID], []string{"t-1"}) || !slices.Equal(d[HeaderUserID], []string{"u-1"}) {
		t.Fatalf("derived metadata wrong: %v", d)
	}

	// A bare context accepts its first entry. 空上下文可以写入首个条目。
	fresh := WithRequestMetadataValues(context.Background(), HeaderColorTag, "gray")
	if got := GetRequestMetadata(fresh, HeaderColorTag); got != "gray" {
		t.Fatalf("got %q, want gray", got)
	}
}

func TestWithRequestMetadataMerges(t *testing.T) {
	base := WithRequestMetadataLists(context.Background(), RequestMetadataLists{HeaderTraceID: {"t-1"}})
	merged := WithRequestMetadataLists(base, RequestMetadataLists{HeaderTraceID: {"t-2"}, HeaderUserID: {"u-1"}})

	m := mustMD(t, merged)
	if !slices.Equal(m[HeaderTraceID], []string{"t-2"}) || !slices.Equal(m[HeaderUserID], []string{"u-1"}) {
		t.Fatalf("merge wrong: %v", m)
	}
	if !slices.Equal(mustMD(t, base)[HeaderTraceID], []string{"t-1"}) {
		t.Fatal("WithRequestMetadata mutated the parent context")
	}
	if WithRequestMetadataLists(base, nil) != base {
		t.Fatal("WithRequestMetadataLists(empty) should return ctx unchanged")
	}
}

func TestWithoutRequestMetadata(t *testing.T) {
	base := WithRequestMetadataLists(context.Background(), RequestMetadataLists{
		HeaderTraceID: {"t-1"},
		HeaderUserID:  {"u-1"},
	})
	stripped := WithoutRequestMetadata(base, HeaderUserID)

	if got := GetRequestMetadata(stripped, HeaderUserID); got != "" {
		t.Fatalf("got %q, want key removed", got)
	}
	if got := GetRequestMetadata(stripped, HeaderTraceID); got != "t-1" {
		t.Fatalf("got %q, want t-1 retained", got)
	}
	if got := GetRequestMetadata(base, HeaderUserID); got != "u-1" {
		t.Fatal("WithoutRequestMetadata mutated the parent context")
	}
	if WithoutRequestMetadata(base) != base {
		t.Fatal("WithoutRequestMetadata() with no keys should return ctx unchanged")
	}
}

func mustMD(t *testing.T, ctx context.Context) RequestMetadataLists {
	t.Helper()
	md, ok := RequestMetadataFromContext(ctx)
	if !ok {
		t.Fatal("expected metadata on context")
	}
	return md
}

// TestMetadataValueOwnership checks ordering and isolates every read and write boundary.
// TestMetadataValueOwnership 验证值的顺序，并检查读写两端的切片隔离。
func TestMetadataValueOwnership(t *testing.T) {
	src := RequestMetadataLists{"tag": {"red", "", "blue"}}
	parent := WithRequestMetadataLists(t.Context(), src)
	clone := src.Clone()
	clone["tag"][0] = "changed"
	if src["tag"][0] != "red" {
		t.Fatal("Clone shares its value slice")
	}
	extra := []string{"green", "green"}
	child := AppendRequestMetadata(parent, "tag", extra...)
	extra[0] = "changed"
	src["tag"][0] = "changed"
	GetRequestMetadataValues(child, "tag")[0] = "changed"
	snapshot := mustMD(t, child)
	snapshot["tag"][1] = "changed"
	delete(snapshot, "tag")
	if got := GetRequestMetadataValues(child, "tag"); !slices.Equal(got, []string{"red", "", "blue", "green", "green"}) {
		t.Errorf("child values = %q", got)
	}
	if got := GetRequestMetadataValues(parent, "tag"); !slices.Equal(got, []string{"red", "", "blue"}) {
		t.Errorf("parent values = %q", got)
	}
	replaced := WithRequestMetadataValues(child, "tag", "one", "two")
	if got := GetRequestMetadataValues(replaced, "tag"); !slices.Equal(got, []string{"one", "two"}) {
		t.Errorf("replacement values = %q", got)
	}
}

// TestForwardRequestMetadata verifies selection and ownership across sibling calls.
// TestForwardRequestMetadata 验证不同下游调用的选键和数据隔离。
func TestForwardRequestMetadata(t *testing.T) {
	parent := WithRequestMetadataLists(t.Context(), RequestMetadataLists{
		"Tags": {"a", "", "a"}, "private": {"local"},
	})
	if md := OutgoingMetadataFromContext(parent); len(md) != 0 {
		t.Fatalf("unexpected outgoing: %v", md)
	}
	first := ForwardRequestMetadata(parent, "Tags", "missing", "Tags")
	second := ForwardRequestMetadata(first, "private")
	if got := OutgoingMetadataFromContext(second); len(got) != 1 || !slices.Equal(got["private"], []string{"local"}) {
		t.Fatalf("reselection = %v", got)
	}
	if got := OutgoingMetadataFromContext(ForwardRequestMetadata(first)); len(got) != 0 {
		t.Fatalf("empty selection = %v", got)
	}
	values := []string{"out", "again"}
	edited := WithOutgoingMetadataValues(first, "TAGS", values...)
	values[0] = "changed"
	OutgoingMetadataFromContext(edited)["tags"][0] = "changed"
	if got := OutgoingMetadataFromContext(edited)["tags"]; !slices.Equal(got, []string{"out", "again"}) {
		t.Fatalf("edited = %q", got)
	}
	if got := OutgoingMetadataFromContext(first)["tags"]; !slices.Equal(got, []string{"a", "", "a"}) {
		t.Fatalf("parent selection = %q", got)
	}
	if got := GetRequestMetadataValues(edited, "Tags"); !slices.Equal(got, []string{"a", "", "a"}) {
		t.Fatalf("incoming = %q", got)
	}
	if got := OutgoingMetadataFromContext(WithOutgoingMetadataValues(edited, "tags")); len(got) != 0 {
		t.Fatalf("after removal = %v", got)
	}
}
