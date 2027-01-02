package s3

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/projectbooth/booth-storage/internal/backend/s3/iamtest"
)

func noRecord(context.Context, SeaweedFSLease) error { return nil }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (q *iamQueue) waiters() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.waiting
}

// A request that gives up while queued must never have reached SeaweedFS: no user was
// created, so there is nothing to clean up. And it must not take its place in the queue
// with it.
func TestMintQueue_CancelledWhileWaitingCreatesNoUser(t *testing.T) {
	srv := iamtest.New(t)
	q := Config{Endpoint: srv.URL}.iamQueue()
	release, err := q.wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- fakeIAMMint(ctx, srv, noRecord) }()
	waitFor(t, "the mint to queue", func() bool { return q.waiters() == 1 })
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("mint error = %v, want context.Canceled", err)
	}
	release()

	if n := srv.Calls("CreateUser"); n != 0 {
		t.Errorf("CreateUser calls = %d, want 0", n)
	}
	if got := srv.Users(); len(got) != 0 {
		t.Errorf("users = %v, want none", got)
	}
	if err := fakeIAMMint(context.Background(), srv, noRecord); err != nil {
		t.Errorf("the next mint = %v, want success", err)
	}
}

func TestMintQueue_WaitBoundRefusesBeforeCreatingAUser(t *testing.T) {
	old := seaweedfsQueueWait
	seaweedfsQueueWait = 50 * time.Millisecond
	t.Cleanup(func() { seaweedfsQueueWait = old })

	srv := iamtest.New(t)
	release, err := Config{Endpoint: srv.URL}.iamQueue().wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := fakeIAMMint(context.Background(), srv, noRecord); !errors.Is(err, ErrSeaweedFSBusy) {
		t.Fatalf("mint error = %v, want ErrSeaweedFSBusy", err)
	}
	if n := srv.Calls("CreateUser"); n != 0 {
		t.Errorf("CreateUser calls = %d, want 0", n)
	}
}

// One turn per server, shared by every backend on it, and separate between servers.
func TestMintQueue_OneMintAtATimePerServer(t *testing.T) {
	srv := iamtest.New(t)
	var mu sync.Mutex
	running, most := 0, 0
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := fakeIAMMint(context.Background(), srv, func(context.Context, SeaweedFSLease) error {
				mu.Lock()
				running++
				most = max(most, running)
				mu.Unlock()
				time.Sleep(10 * time.Millisecond)
				mu.Lock()
				running--
				mu.Unlock()
				return nil
			})
			if err != nil {
				t.Errorf("mint: %v", err)
			}
		}()
	}
	wg.Wait()
	if most != 1 {
		t.Errorf("most mints running at once = %d, want 1", most)
	}

	a := Config{Endpoint: "http://one:8333", Bucket: "lake"}
	if a.iamQueue() != (Config{Endpoint: "http://ONE:8333/", Bucket: "spark"}).iamQueue() {
		t.Error("two backends on one server have separate queues")
	}
	if a.iamQueue() == (Config{Endpoint: "http://two:8333"}).iamQueue() {
		t.Error("two servers share a queue")
	}
}

// A low-priority delete is refused while anyone is waiting, not only while one is running.
func TestMintQueue_YieldGivesWayToWaiters(t *testing.T) {
	q := &iamQueue{turn: make(chan struct{}, 1)}
	q.addWaiting(1)
	if _, err := q.yield(); !errors.Is(err, ErrSeaweedFSBusy) {
		t.Errorf("yield with a waiter = %v, want ErrSeaweedFSBusy", err)
	}
	q.addWaiting(-1)
	release, err := q.yield()
	if err != nil {
		t.Fatalf("yield on an idle queue = %v", err)
	}
	if _, err := q.yield(); !errors.Is(err, ErrSeaweedFSBusy) {
		t.Errorf("yield while the turn is taken = %v, want ErrSeaweedFSBusy", err)
	}
	release()
}
