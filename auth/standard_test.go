package auth

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
)

func TestStandardAuthServiceRetriesAfterTransientOpenFailureAndMemoizesSuccess(t *testing.T) {
	resetStandardAuthStateForTest(t)
	t.Setenv("DATABASE_URL", "postgres://user:pass@127.0.0.1:5432/app?sslmode=disable")

	origOpen := openStandardAuthPool
	t.Cleanup(func() { openStandardAuthPool = origOpen })

	var calls atomic.Int32
	openStandardAuthPool = func(ctx context.Context, rawURL string) (*sql.DB, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("temporary database outage")
		}
		return sql.OpenDB(&authSQLScript{}), nil
	}

	if _, err := standardAuthService(context.Background()); err == nil {
		t.Fatal("first open unexpectedly succeeded")
	}
	first, err := standardAuthService(context.Background())
	if err != nil {
		t.Fatalf("second open after transient failure failed: %v", err)
	}
	second, err := standardAuthService(context.Background())
	if err != nil {
		t.Fatalf("third call failed: %v", err)
	}
	if first != second {
		t.Fatal("expected successful standard auth service to be memoized")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("open calls = %d, want 2", got)
	}
}

func TestStandardAuthServiceDoesNotHoldMutexAcrossOpenAndRespectsWaiterCancel(t *testing.T) {
	resetStandardAuthStateForTest(t)
	t.Setenv("DATABASE_URL", "postgres://user:pass@127.0.0.1:5432/app?sslmode=disable")

	origOpen := openStandardAuthPool
	t.Cleanup(func() { openStandardAuthPool = origOpen })

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	openStandardAuthPool = func(ctx context.Context, rawURL string) (*sql.DB, error) {
		calls.Add(1)
		close(entered)
		<-release
		return sql.OpenDB(&authSQLScript{}), nil
	}

	firstDone := make(chan *Service, 1)
	go func() {
		svc, err := standardAuthService(context.Background())
		if err != nil {
			t.Errorf("first open failed: %v", err)
			firstDone <- nil
			return
		}
		firstDone <- svc
	}()

	<-entered

	// Mutex must not be held while openStandardAuthPool is running.
	UseStandard()
	if !standardAuthEnabled() {
		t.Fatal("expected UseStandard to succeed while database open is in flight")
	}

	// A waiter whose context cancels returns promptly without poisoning the in-flight open.
	waitCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := standardAuthService(waitCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter error = %v, want context.Canceled", err)
	}

	// Another concurrent waiter shares the single in-flight open.
	secondDone := make(chan *Service, 1)
	go func() {
		svc, err := standardAuthService(context.Background())
		if err != nil {
			t.Errorf("concurrent waiter failed: %v", err)
			secondDone <- nil
			return
		}
		secondDone <- svc
	}()

	close(release)
	first := <-firstDone
	second := <-secondDone
	if first == nil || first != second {
		t.Fatalf("expected concurrent callers to receive same initialized service, got %v and %v", first, second)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("open calls = %d, want 1", got)
	}
}
