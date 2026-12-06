package taskgroup

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPanicIsReportedAsError(t *testing.T) {
	tg := NewTaskGroup(context.Background(), 2)
	tg.Go(func() error { panic("boom") })
	if err := tg.Wait(); err == nil {
		t.Fatal("Wait returned nil although a task panicked")
	}
}

func TestZeroLimitDoesNotBlock(t *testing.T) {
	done := make(chan error, 1)
	go func() {
		tg := NewUninterruptibleTaskGroup(context.Background(), 0)
		tg.Go(func() error { return nil })
		done <- tg.Wait()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Go blocked forever with limit 0")
	}
}

func TestRunCancelsScannerAndWaitsForCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		finishCleanup := make(chan struct{})
		cleaned := make(chan struct{})
		consumerErr := errors.New("consumer failed")

		var scannerErr error
		scanner := func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			scannerErr = ctx.Err()
			<-finishCleanup
			close(cleaned)
			return scannerErr
		}
		consumer := func(context.Context) error {
			<-started
			return consumerErr
		}

		var runErr error
		var cleanedAtReturn bool
		go func() {
			runErr = Run(parent, 2, scanner, consumer)
			select {
			case <-cleaned:
				cleanedAtReturn = true
			default:
			}
		}()

		// Keep cleanup blocked until the scanner and the caller have both settled.
		synctest.Wait()
		if scannerErr != context.Canceled {
			t.Errorf("scanner context error = %v, want context.Canceled", scannerErr)
		}
		close(finishCleanup)
		synctest.Wait()
		if !cleanedAtReturn {
			t.Error("scanner cleanup was incomplete when Run returned")
		}
		if runErr != consumerErr {
			t.Errorf("Run returned %v, want the original consumer error %v", runErr, consumerErr)
		}
	})
}

func TestRunRespectsLimit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		want  int
	}{
		{"two slots", 2, 2},
		{"zero uses one slot", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan struct{}, 3)
				release := make(chan struct{})
				task := func(context.Context) error {
					started <- struct{}{}
					<-release
					return nil
				}
				done := make(chan error, 1)
				go func() { done <- Run(t.Context(), tc.limit, task, task, task) }()
				synctest.Wait()
				if got := len(started); got != tc.want {
					t.Errorf("started %d tasks while blocked, want %d", got, tc.want)
				}
				close(release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if got := len(started); got != 3 {
					t.Errorf("started %d tasks in total, want 3", got)
				}
			})
		})
	}
}

func TestRunReportsPanic(t *testing.T) {
	err := Run(t.Context(), 1, func(context.Context) error { panic("boom") })
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Run returned %v, want an error reporting the panic", err)
	}
}

type testUser struct{ id int }

func TestBothReturnsValuesInArgumentOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wantUser := &testUser{id: 42}
		ordersDone := make(chan struct{})
		user, count, err := Both(t.Context(),
			func(context.Context) (*testUser, error) {
				<-ordersDone
				synctest.Wait() // Let the order task finish returning to Run.
				return wantUser, nil
			},
			func(context.Context) (int64, error) {
				defer close(ordersDone)
				return 7, nil
			},
		)
		if user != wantUser || count != 7 || err != nil {
			t.Fatalf("Both = (%p, %d, %v), want (%p, 7, nil)", user, count, err, wantUser)
		}
	})
}

func TestBothDiscardsValuesOnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errOrders := errors.New("order count failed")
		userDone := make(chan struct{})
		user, count, err := Both(t.Context(),
			func(context.Context) (*testUser, error) {
				defer close(userDone)
				return &testUser{id: 42}, nil
			},
			func(context.Context) (int64, error) {
				<-userDone
				synctest.Wait() // The user result is available before counting fails.
				return 7, errOrders
			},
		)
		if user != nil || count != 0 || err != errOrders {
			t.Fatalf("Both = (%v, %d, %v), want (nil, 0, original errOrders)", user, count, err)
		}
	})
}
