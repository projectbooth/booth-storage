package s3

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// SeaweedFS runs IAM changes one at a time and rewrites every identity for most of them,
// so sending it several mints at once finishes none of them sooner. It only makes each
// slower, until booth-core's 30s deadline cancels them partway through. Queueing here
// instead means a request that can't be served in time is refused before it has created
// anything.
//
// The queue is per process: with more than one replica, each has its own.

// ErrSeaweedFSBusy means the server's IAM queue had no turn to give. Nothing was changed
// on SeaweedFS, and the same call may succeed later.
var ErrSeaweedFSBusy = errors.New("seaweedfs is busy with other credential requests")

// seaweedfsQueueWait is the longest anything waits for its turn. It is below booth-core's
// 30s provider deadline, so a caller gets an answer rather than a timeout. A variable only
// so tests needn't wait this long.
var seaweedfsQueueWait = 20 * time.Second

type iamQueue struct {
	turn chan struct{} // holds one token while somebody has the turn

	mu      sync.Mutex
	waiting int
}

var (
	iamQueuesMu sync.Mutex
	iamQueues   = map[string]*iamQueue{}
)

// SeaweedFSServer identifies the server cfg points at. Backends that differ only in bucket
// or prefix share one server, and so one set of IAM users and one queue.
func SeaweedFSServer(cfg Config) string {
	return strings.ToLower(strings.TrimRight(cfg.Endpoint, "/"))
}

func (cfg Config) iamQueue() *iamQueue {
	iamQueuesMu.Lock()
	defer iamQueuesMu.Unlock()
	key := SeaweedFSServer(cfg)
	q := iamQueues[key]
	if q == nil {
		q = &iamQueue{turn: make(chan struct{}, 1)}
		iamQueues[key] = q
	}
	return q
}

// wait takes a turn, first come first served, for at most seaweedfsQueueWait.
func (q *iamQueue) wait(ctx context.Context) (release func(), err error) {
	q.addWaiting(1)
	defer q.addWaiting(-1)
	t := time.NewTimer(seaweedfsQueueWait)
	defer t.Stop()
	select {
	case q.turn <- struct{}{}:
		// The caller may have given up at the same moment; select picks either.
		if err := ctx.Err(); err != nil {
			q.release()
			return nil, err
		}
		return q.release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
		return nil, ErrSeaweedFSBusy
	}
}

// yield takes a turn only if nobody has it and nobody is waiting for it.
func (q *iamQueue) yield() (release func(), err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting > 0 {
		return nil, ErrSeaweedFSBusy
	}
	select {
	case q.turn <- struct{}{}:
		return q.release, nil
	default:
		return nil, ErrSeaweedFSBusy
	}
}

func (q *iamQueue) release() { <-q.turn }

func (q *iamQueue) addWaiting(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting += n
}
