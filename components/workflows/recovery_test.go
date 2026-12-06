package workflows_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/claimcheck"
	"github.com/apus-run/gala/components/workflows/memory"
	"github.com/apus-run/gala/components/workflows/store"
)

func TestLeaseExpiryCancelsStepWhileRenewalIsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		persistence := &blockedRenewal{Store: memory.New(), entered: entered, release: release}
		ref := workflows.NewRef[bool, bool](workflows.DefinitionKey{Name: "blocked-renewal", Version: 1})
		causes := make(chan error, 1)
		var calls atomic.Int32
		registry := workflows.NewRegistry()
		check(t, registry.Register(ref, func(run *workflows.Run, input bool) (bool, error) {
			return run.Step("work", func(ctx context.Context) (bool, error) {
				if calls.Add(1) == 1 {
					<-ctx.Done()
					causes <- context.Cause(ctx)
					return false, ctx.Err()
				}
				return input, nil
			})
		}))
		const ttl = 3 * time.Second
		first := newWorker(t, persistence, registry, workflows.WithLeaseTTL(ttl), workflows.WithConcurrency(1))
		client := newClient(t, persistence)
		handle := start(t, client, ref, true)
		type result struct {
			workflow workflows.AdvanceResult
			err      error
		}
		done := make(chan result, 1)
		go func() {
			res, err := first.Advance(t.Context(), handle.ID())
			done <- result{res, err}
		}()
		receive(t, entered)
		time.Sleep(ttl)
		synctest.Wait()
		select {
		case cause := <-causes:
			if !errors.Is(cause, workflows.ErrLeaseLost) {
				t.Fatalf("step cancelled with %v", cause)
			}
		default:
			t.Fatal("lease expired while the step's context remained active")
		}
		select {
		case res := <-done:
			t.Fatalf("Advance returned while renewal was still in flight: %+v", res)
		default:
		}

		replacement := newWorker(t, persistence.Store, registry)
		advance(t, replacement, handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
		unblock()
		res := receive(t, done)
		check(t, res.err)
		if res.workflow.State != workflows.AdvanceLeaseLost || calls.Load() != 2 {
			t.Fatalf("original Advance = %+v, calls = %d", res.workflow, calls.Load())
		}
	})
}

type blockedRenewal struct {
	*memory.Store
	entered chan struct{}
	release <-chan struct{}
}

func (s *blockedRenewal) Renew(ctx context.Context, _ store.Lease, _ time.Duration) (store.Lease, error) {
	close(s.entered)
	<-s.release
	return store.Lease{}, ctx.Err()
}

func TestSuccessfulRenewalsExtendTheExecutionDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		persistence := memory.New()
		ref := workflows.NewRef[bool, bool](workflows.DefinitionKey{Name: "lease-extensions", Version: 1})
		registry := workflows.NewRegistry()
		check(t, registry.Register(ref, func(run *workflows.Run, input bool) (bool, error) {
			return run.Step("long work", func(ctx context.Context) (bool, error) {
				select {
				case <-ctx.Done():
					return false, context.Cause(ctx)
				case <-time.After(8 * time.Second):
					return input, nil
				}
			})
		}))
		client := newClient(t, persistence)
		handle := start(t, client, ref, true)
		worker := newWorker(t, persistence, registry, workflows.WithLeaseTTL(3*time.Second))
		advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
		result, err := handle.Result(t.Context())
		check(t, err)
		if !result {
			t.Fatal("the step did not survive successive lease renewals")
		}
	})
}

func TestClaimCheckIOFailurePreservesWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name      string
		replay    bool
		putFails  bool
		wantCalls int
	}{
		{name: "read during replay", replay: true, wantCalls: 1},
		{name: "first read after writing", wantCalls: 1},
		{name: "write step output", putFails: true, wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logical := testClock{base: time.Now()}
			persistence := memory.New()
			blobs := &unavailableBlobs{data: make(map[string][]byte)}
			codec := claimcheck.New(nil, claimcheck.WithBlobStore(blobs), claimcheck.WithOffloadThreshold(16),
				claimcheck.WithCompressor(nil))
			ref := workflows.NewRef[string, string](workflows.DefinitionKey{Name: "claimcheck-recovery", Version: 1})
			registry := workflows.NewRegistry()
			calls := 0
			check(t, registry.Register(ref, func(run *workflows.Run, _ string) (string, error) {
				result, err := run.Step("business-call", func(context.Context) (string, error) {
					calls++
					return strings.Repeat("receipt", 16), nil
				}, workflows.WithStepRetry(workflows.RetryPolicy{MaxAttempts: 1}))
				if err != nil {
					return "", err
				}
				if tc.replay {
					err = run.Sleep("replay-boundary", time.Second)
				}
				return result, err
			}))
			encoding := workflows.WithCodec(codec)
			clock := workflows.WithClock(logical.now)
			client := newClient(t, persistence, encoding, clock)
			worker := newWorker(t, persistence, registry, encoding, clock)
			handle := start(t, client, ref, "input", workflows.WithPurgeData())
			if tc.replay {
				advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusWaiting)
				logical.move(time.Second)
			}
			blobs.putFails, blobs.getFails = tc.putFails, !tc.putFails
			res, err := worker.Advance(t.Context(), handle.ID())
			if !errors.Is(err, workflows.ErrCodecIO) || !errors.Is(err, context.DeadlineExceeded) ||
				res.Status != workflows.StatusWaiting || !res.WakeAt.Equal(logical.now().Add(time.Second)) {
				t.Fatalf("Advance during outage = %+v, %v", res, err)
			}
			run, found, err := persistence.Find(t.Context(), handle.ID())
			check(t, err)
			if !found || run.Purged {
				t.Fatalf("outage purged the retryable run: %+v", run)
			}
			blobs.putFails, blobs.getFails = false, false
			advance(t, worker, handle.ID(), workflows.AdvanceNotDue, "")
			logical.move(time.Second)
			advance(t, worker, handle.ID(), workflows.AdvanceApplied, workflows.StatusCompleted)
			if calls != tc.wantCalls {
				t.Fatalf("business call count = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

type unavailableBlobs struct {
	data               map[string][]byte
	getFails, putFails bool
}

func (b *unavailableBlobs) Put(_ context.Context, key string, value []byte) error {
	if b.putFails {
		return context.DeadlineExceeded
	}
	b.data[key] = bytes.Clone(value)
	return nil
}

func (b *unavailableBlobs) Get(_ context.Context, key string) ([]byte, error) {
	if b.getFails {
		return nil, context.DeadlineExceeded
	}
	return bytes.Clone(b.data[key]), nil
}
