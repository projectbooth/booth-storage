package seaweedfssweep

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sort"
	"time"

	"github.com/projectbooth/booth-storage/internal/backend"
	"github.com/projectbooth/booth-storage/internal/backend/s3"
	"github.com/projectbooth/booth-storage/internal/registry"
)

const (
	// orphanInterval is slower than the lease sweep's: listing users makes SeaweedFS read
	// every identity it has, and orphans are not urgent.
	orphanInterval = 5 * time.Minute
	// orphanGrace is how long a user with no lease must have been seen for before it is
	// deleted. A mint records its lease last, so a user without one may simply be a mint
	// in progress; this has to outlast any mint. It also outlasts the broker's default
	// maximum lease (5 minutes, ADR 0088), so if a second installation shares the same
	// SeaweedFS, its users have expired before this one, which has no record of them,
	// would remove them.
	orphanGrace = 15 * time.Minute
	// orphanBatch and orphanPassTimeout bound one pass. Each delete makes SeaweedFS
	// rewrite its IAM files under the same lock mints need, so a large backlog is worked
	// off over several passes, and each delete waits until no mint is running or queued.
	orphanBatch       = 50
	orphanPassTimeout = 2 * time.Minute
	// orphanRetry is how often a pass checks again while mints have the server busy.
	orphanRetry = time.Second
)

// orphanSweeper finds IAM users that no lease accounts for. The lease sweep cannot: a
// mint that fails before recording its lease leaves nothing in the lease table, so the
// only evidence is the user itself, on the SeaweedFS side.
type orphanSweeper struct {
	deps        Deps
	passTimeout time.Duration
	// firstSeen is when this process first saw each user, per endpoint. SeaweedFS reports
	// no creation date, so this stands in for one. It can only underestimate a user's age:
	// a restart delays deletion by one grace period and never hastens it.
	firstSeen map[string]map[string]time.Time
}

// orphanResult describes one server's pass, for tests and the log line.
type orphanResult struct {
	users, leased, inGrace, orphans, deleted, failed int
}

// RunOrphans sweeps once immediately, which starts the grace period and logs a baseline
// count, and then on orphanInterval until ctx is cancelled. Blocking. It is separate from
// Run so that a slow pass never delays revoking expired leases.
func RunOrphans(ctx context.Context, deps Deps) {
	s := newOrphanSweeper(deps)
	t := time.NewTicker(orphanInterval)
	defer t.Stop()
	for {
		s.sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func newOrphanSweeper(deps Deps) *orphanSweeper {
	return &orphanSweeper{deps: withDefaults(deps), passTimeout: orphanPassTimeout, firstSeen: map[string]map[string]time.Time{}}
}

// sweep runs one pass over every distinct SeaweedFS server, keyed by endpoint in the
// result. Several backends often share a server, and its users are not per-backend, so
// each server is done once, through the first backend whose credentials can list users.
func (s *orphanSweeper) sweep(ctx context.Context) map[string]orphanResult {
	results := map[string]orphanResult{}
	recs, err := s.deps.Registry.ListAll(ctx)
	if err != nil {
		log.Printf("WARN: seaweedfs orphan sweep: listing backends: %v", err)
		return results
	}
	for _, rec := range recs {
		var cfg s3.Config
		if rec.Kind != backend.KindS3 || json.Unmarshal(rec.Config, &cfg) != nil || cfg.CredentialProvider != s3.CredentialProviderSeaweedFSIAM {
			continue
		}
		endpoint := s3.SeaweedFSServer(cfg)
		if _, done := results[endpoint]; done {
			continue
		}
		if res, ok := s.sweepServer(ctx, rec, cfg, endpoint); ok {
			results[endpoint] = res
		}
	}
	return results
}

// sweepServer reports ok=false if the server's users could not be listed.
func (s *orphanSweeper) sweepServer(ctx context.Context, rec registry.Record, cfg s3.Config, endpoint string) (res orphanResult, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, s.passTimeout)
	defer cancel()
	where := rec.Workspace + "/" + rec.ID

	_, creds, err := s.deps.Registry.RawCredentials(ctx, rec.Workspace, rec.ID)
	if err != nil {
		log.Printf("WARN: seaweedfs orphan sweep backend=%s: reading backend: %v", where, err)
		return res, false
	}
	admin := s3.Credentials{AccessKeyID: creds[s3.CredAccessKeyID], SecretAccessKey: creds[s3.CredSecretAccessKey]}
	users, others, err := s3.ListSeaweedFSMintedUsers(ctx, cfg, admin)
	if err != nil {
		log.Printf("WARN: seaweedfs orphan sweep backend=%s: %v", where, err)
		return res, false
	}
	res.users = len(users)

	// Rebuilt from the listing each time, so users that are gone are forgotten.
	now := s.deps.Now()
	seen := make(map[string]time.Time, len(users))
	for _, u := range users {
		if t, known := s.firstSeen[endpoint][u]; known {
			seen[u] = t
		} else {
			seen[u] = now
		}
	}
	s.firstSeen[endpoint] = seen

	// Read after the listing, so a lease recorded in between is seen. Without this answer
	// an orphan can't be told from a live credential, so nothing is deleted.
	leased, err := s.deps.Leases.UnsweptUserNames(ctx, users)
	if err != nil {
		log.Printf("WARN: seaweedfs orphan sweep backend=%s booth_users=%d: reading leases, nothing deleted: %v", where, res.users, err)
		return res, true
	}
	var orphans []string
	for _, u := range users {
		switch {
		case leased[u]:
			res.leased++
		case now.Sub(seen[u]) < orphanGrace:
			res.inGrace++
		default:
			orphans = append(orphans, u)
		}
	}
	res.orphans = len(orphans)
	sort.Slice(orphans, func(i, j int) bool {
		a, b := seen[orphans[i]], seen[orphans[j]]
		if !a.Equal(b) {
			return a.Before(b)
		}
		return orphans[i] < orphans[j]
	})

	for _, u := range orphans[:min(len(orphans), orphanBatch)] {
		err := deleteWhenIdle(ctx, cfg, admin, u)
		if errors.Is(err, s3.ErrSeaweedFSBusy) {
			break // mints kept the server busy to the end of this pass; the rest wait for the next
		}
		if err != nil {
			res.failed++
			log.Printf("WARN: seaweedfs orphan sweep failed backend=%s user=%s: %v", where, u, err)
			continue
		}
		res.deleted++
		log.Printf("audit: seaweedfs orphan deleted backend=%s user=%s", where, u)
	}

	// booth_users is the number to watch: it should stay near leased. A steady climb is
	// the 2026-11-25 leak happening again.
	log.Printf("audit: seaweedfs iam users backend=%s booth_users=%d other_users=%d leased=%d in_grace=%d orphans=%d deleted=%d failed=%d",
		where, res.users, others, res.leased, res.inGrace, res.orphans, res.deleted, res.failed)
	return res, true
}

// deleteWhenIdle deletes one orphan once no mint is running or waiting. It returns
// ErrSeaweedFSBusy if that doesn't happen before ctx ends.
func deleteWhenIdle(ctx context.Context, cfg s3.Config, admin s3.Credentials, user string) error {
	for {
		if ctx.Err() != nil {
			return s3.ErrSeaweedFSBusy
		}
		err := s3.DeleteSeaweedFSIAMLease(ctx, cfg, admin, user, "", false)
		if !errors.Is(err, s3.ErrSeaweedFSBusy) {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(orphanRetry):
		}
	}
}
