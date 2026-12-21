package page

import (
	"math"
	"slices"
	"strconv"
	"testing"
)

func TestResultMap(t *testing.T) {
	t.Parallel()
	source := Result[int]{Items: []int{4, 5}, Total: 5, Page: 2, PageSize: 3, TotalPages: 2}
	result := source.Map(strconv.Itoa)
	if !slices.Equal(result.Items, []string{"4", "5"}) || result.Total != 5 || result.Page != 2 || result.PageSize != 3 || result.TotalPages != 2 {
		t.Fatalf("mapped page: %+v", result)
	}
	source.Items = nil
	if empty := source.Map(strconv.Itoa); empty.Items == nil || len(empty.Items) != 0 {
		t.Fatalf("expected empty array, got %#v", empty.Items)
	}
}

func TestRequestNormalize(t *testing.T) {
	t.Parallel()

	p, s, off := (Request{}).Normalize()
	if p != DefaultPage || s != DefaultPageSize || off != 0 {
		t.Fatalf("unexpected defaults: page=%d size=%d offset=%d", p, s, off)
	}

	p, s, off = (Request{Page: -3, PageSize: 999}).Normalize()
	if p != 1 || s != MaxPageSize || off != 0 {
		t.Fatalf("unexpected clamp: page=%d size=%d offset=%d", p, s, off)
	}

	p, s, off = (Request{Page: 2, PageSize: 250}).NormalizeWithMax(500)
	if p != 2 || s != 250 || off != 250 {
		t.Fatalf("unexpected custom max: page=%d size=%d offset=%d", p, s, off)
	}

	if _, size, _ := (Request{}).NormalizeWithMax(5); size != 5 {
		t.Errorf("default size exceeds custom cap: %d", size)
	}
	if _, _, offset := (Request{Page: math.MaxInt}).Normalize(); offset != math.MaxInt {
		t.Errorf("overflowing offset = %d, want saturated offset", offset)
	}
	if _, _, offset := (Request{Page: math.MaxInt/2 + 1, PageSize: 2}).Normalize(); offset != math.MaxInt-1 {
		t.Errorf("last valid offset = %d", offset)
	}
}
