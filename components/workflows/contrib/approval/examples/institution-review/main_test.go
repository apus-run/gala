package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCrossInstitutionReview(t *testing.T) {
	var out bytes.Buffer
	if err := runExample(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	for _, phrase := range []string{"All", "Any", "Quorum 2/3 | 第一轮 v1", "Quorum 2/3 | 第二轮 v2", "原席位转交 C 的替补成员", "C | redacted-contract/v2 | approve | open", "v2 已决议，待应用", "v2 已应用一次"} {
		if !strings.Contains(out.String(), phrase) {
			t.Fatalf("missing %q in:\n%s", phrase, out.String())
		}
	}
}
