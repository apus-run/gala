package server

import (
	"context"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func propSeed() uint64 {
	if raw := os.Getenv("GALA_PROP_SEED"); raw != "" {
		if v, err := strconv.ParseUint(raw, 10, 64); err == nil {
			return v
		}
	}
	return 20261208
}

func propIters(defaultN, shortN int) int {
	if raw := os.Getenv("GALA_PROP_ITERS"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	if testing.Short() {
		return shortN
	}
	return defaultN
}

func equalMD(a, b RequestMetadata) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !slices.Equal(av, bv) {
			return false
		}
	}
	return true
}

func mutateMD(md RequestMetadata) {
	if md == nil {
		return
	}
	for k, vs := range md {
		if len(vs) > 0 {
			vs[0] = "MUTATED"
		}
		md[k] = append(vs, "EXTRA")
	}
	md["injected-key"] = []string{"bad"}
}

func TestProperty_RequestMetadataIsolationAndCaseFolding(t *testing.T) {
	seed := propSeed()
	iters := propIters(100, 25)
	rng := rand.New(rand.NewPCG(seed, seed+19))

	headerPool := []string{"X-App-Trace-Id", "X-App-User-Id", "X-App-Color-Tag", "X-Custom-Hdr"}
	appKeyPool := []string{"TenantID", "tenantid", "Role", "Region"}
	valPool := []string{"v1", "v2", "v3", ""}

	randVals := func() []string {
		n := 1 + rng.IntN(3)
		out := make([]string, n)
		for i := range n {
			out[i] = valPool[rng.IntN(len(valPool))]
		}
		return out
	}

	for iter := range iters {
		ctx := t.Context()
		for step := range 20 {
			parentIn, parentInOK := RequestMetadataFromContext(ctx)
			parentInSnap := parentIn.Clone()
			parentOutSnap := OutgoingMetadataFromContext(ctx).Clone()

			// Mutate returned snapshots immediately to verify caller mutation cannot corrupt parent ctx.
			mutateMD(parentIn)
			if parentOut := OutgoingMetadataFromContext(ctx); parentOut != nil {
				mutateMD(parentOut)
			}

			var next context.Context
			op := rng.IntN(6)
			switch op {
			case 0: // ExtractRequestHeaders
				hdr := headerPool[rng.IntN(len(headerPool))]
				vals := randVals()
				next, _ = ExtractRequestHeaders(ctx, []string{hdr}, func(name string) []string {
					if strings.EqualFold(name, hdr) {
						return vals
					}
					return nil
				})
				// Verify case-insensitive lookup for extracted header.
				if got := GetRequestMetadataValues(next, strings.ToUpper(hdr)); !slices.Equal(got, vals) {
					t.Fatalf("seed=%d iter=%d step=%d: header case-fold mismatch got=%v want=%v", seed, iter, step, got, vals)
				}
				if got := GetRequestMetadataValues(next, strings.ToLower(hdr)); !slices.Equal(got, vals) {
					t.Fatalf("seed=%d iter=%d step=%d: header lowercase mismatch got=%v want=%v", seed, iter, step, got, vals)
				}
			case 1: // WithRequestMetadata (exact app key)
				k := appKeyPool[rng.IntN(len(appKeyPool))]
				vals := randVals()
				input := RequestMetadata{k: vals}
				next = WithRequestMetadata(ctx, input)
				vals[0] = "MUTATED_INPUT"
				if got := GetRequestMetadataValues(next, k); len(got) > 0 && got[0] == "MUTATED_INPUT" {
					t.Fatalf("seed=%d iter=%d step=%d: WithRequestMetadata aliased input slice", seed, iter, step)
				}
			case 2: // AppendRequestMetadata
				k := appKeyPool[rng.IntN(len(appKeyPool))]
				next = AppendRequestMetadata(ctx, k, randVals()...)
			case 3: // WithoutRequestMetadata
				k := headerPool[rng.IntN(len(headerPool))]
				if rng.IntN(2) == 0 {
					k = appKeyPool[rng.IntN(len(appKeyPool))]
				}
				next = WithoutRequestMetadata(ctx, k)
			case 4: // ForwardRequestMetadata (must not alter incoming)
				k := headerPool[rng.IntN(len(headerPool))]
				next = ForwardRequestMetadata(ctx, k)
				nextIn, _ := RequestMetadataFromContext(next)
				if !equalMD(nextIn, parentInSnap) {
					t.Fatalf("seed=%d iter=%d step=%d: ForwardRequestMetadata mutated incoming", seed, iter, step)
				}
			case 5: // WithOutgoingMetadataValues (must not alter incoming)
				k := headerPool[rng.IntN(len(headerPool))]
				next = WithOutgoingMetadataValues(ctx, k, randVals()...)
				nextIn, _ := RequestMetadataFromContext(next)
				if !equalMD(nextIn, parentInSnap) {
					t.Fatalf("seed=%d iter=%d step=%d: WithOutgoingMetadataValues mutated incoming", seed, iter, step)
				}
			}

			// Verify parent ctx was completely untouched by next and by snapshot mutations.
			afterIn, afterInOK := RequestMetadataFromContext(ctx)
			afterOut := OutgoingMetadataFromContext(ctx)
			if afterInOK != parentInOK || !equalMD(afterIn, parentInSnap) {
				t.Fatalf("seed=%d iter=%d step=%d op=%d: parent incoming mutated: got=%v want=%v",
					seed, iter, step, op, afterIn, parentInSnap)
			}
			if !equalMD(afterOut, parentOutSnap) {
				t.Fatalf("seed=%d iter=%d step=%d op=%d: parent outgoing mutated: got=%v want=%v",
					seed, iter, step, op, afterOut, parentOutSnap)
			}

			// Mutate returned values slice from GetRequestMetadataValues to verify isolation.
			for k := range maps.Keys(afterIn) {
				vs := GetRequestMetadataValues(next, k)
				if len(vs) > 0 {
					vs[0] = "MUTATED_GET"
				}
			}
			ctx = next
		}
	}
}
