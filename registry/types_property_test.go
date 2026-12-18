package registry

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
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

func randInstance(rng *rand.Rand) *ServiceInstance {
	nEp := rng.IntN(6)
	eps := make([]string, nEp)
	for i := range nEp {
		eps[i] = fmt.Sprintf("grpc://10.0.0.%d:%d", 1+rng.IntN(5), 9000+rng.IntN(5))
	}
	nMeta := rng.IntN(4)
	var md map[string]string
	if nMeta > 0 {
		md = make(map[string]string, nMeta)
		for range nMeta {
			md[fmt.Sprintf("k%d", rng.IntN(4))] = fmt.Sprintf("v%d", rng.IntN(4))
		}
	}
	return &ServiceInstance{
		ID:        fmt.Sprintf("id-%d", rng.IntN(4)),
		Name:      fmt.Sprintf("svc-%d", rng.IntN(4)),
		Version:   fmt.Sprintf("v%d", rng.IntN(3)),
		Metadata:  md,
		Endpoints: eps,
	}
}

func TestProperty_ServiceInstanceEqualAndClone(t *testing.T) {
	seed := propSeed()
	iters := propIters(300, 80)
	rng := rand.New(rand.NewPCG(seed+53, seed+59))

	for iter := range iters {
		a := randInstance(rng)
		b := a.Clone()
		c := a.Clone()

		// Reflexive
		if !a.Equal(a) { //nolint:gocritic // Verify reflexivity with the same instance.
			t.Fatalf("seed=%d iter=%d: reflexive Equal failed", seed, iter)
		}

		// Permutation invariance on Endpoints
		rng.Shuffle(len(b.Endpoints), func(i, j int) { b.Endpoints[i], b.Endpoints[j] = b.Endpoints[j], b.Endpoints[i] })
		rng.Shuffle(len(c.Endpoints), func(i, j int) { c.Endpoints[i], c.Endpoints[j] = c.Endpoints[j], c.Endpoints[i] })

		if !a.Equal(b) || !b.Equal(a) {
			t.Fatalf("seed=%d iter=%d: symmetry/permutation Equal failed: a=%+v b=%+v", seed, iter, a, b)
		}
		if !b.Equal(c) || !a.Equal(c) {
			t.Fatalf("seed=%d iter=%d: transitivity Equal failed", seed, iter)
		}

		// Clone deep-copy isolation
		before := a.Clone()
		if len(b.Endpoints) > 0 {
			b.Endpoints[0] = "mutated://endpoint"
		}
		if b.Metadata == nil {
			b.Metadata = map[string]string{}
		}
		b.Metadata["mutated"] = "yes"
		if !a.Equal(before) {
			t.Fatalf("seed=%d iter=%d: mutating Clone corrupted original instance", seed, iter)
		}
		if a.Equal(b) {
			t.Fatalf("seed=%d iter=%d: mutated Clone still Equal to original", seed, iter)
		}
	}
}

func TestProperty_ValidateRejectsSlash(t *testing.T) {
	seed := propSeed()
	iters := propIters(300, 80)
	rng := rand.New(rand.NewPCG(seed+61, seed+67))

	randSeg := func() string {
		const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789-_."
		n := rng.IntN(8)
		buf := make([]byte, n)
		for i := range n {
			buf[i] = alphabet[rng.IntN(len(alphabet))]
		}
		return string(buf)
	}

	for iter := range iters {
		badName := randSeg() + "/" + randSeg()
		ins := &ServiceInstance{Name: badName, ID: "ok-id"}
		if err := ins.Validate(); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("seed=%d iter=%d: Validate(Name=%q) = %v, want ErrInvalidName", seed, iter, badName, err)
		}

		badID := randSeg() + "/" + randSeg()
		ins2 := &ServiceInstance{Name: "ok-name", ID: badID}
		if err := ins2.Validate(); !errors.Is(err, ErrInvalidID) {
			t.Fatalf("seed=%d iter=%d: Validate(ID=%q) = %v, want ErrInvalidID", seed, iter, badID, err)
		}
	}
}
