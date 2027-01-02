package seaweedfssweep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/projectbooth/booth-storage/internal/backend"
	"github.com/projectbooth/booth-storage/internal/backend/s3"
	"github.com/projectbooth/booth-storage/internal/backend/s3/iamtest"
	"github.com/projectbooth/booth-storage/internal/registry"
	"github.com/projectbooth/booth-storage/internal/seaweedfslease"
)

func mintedName(n int) string { return fmt.Sprintf("booth-00000000-0000-4000-8000-%012d", n) }

// orphanRig is one fake SeaweedFS, registered as a backend, with a clock tests can move.
type orphanRig struct {
	srv    *iamtest.Server
	leases *seaweedfslease.MemoryStore
	reg    *registry.Service
	now    time.Time
	*orphanSweeper
}

func newOrphanRig(t *testing.T) *orphanRig {
	t.Helper()
	r := &orphanRig{srv: iamtest.New(t), leases: seaweedfslease.NewMemoryStore(), reg: newTestRegistry(t), now: time.Now()}
	r.register(t, "ws1", "lake", "seaweedfs-iam")
	r.orphanSweeper = newOrphanSweeper(Deps{Leases: r.leases, Registry: r.reg, Now: func() time.Time { return r.now }})
	return r
}

func (r *orphanRig) register(t *testing.T, ws, id, provider string) {
	t.Helper()
	cfg, err := json.Marshal(map[string]any{"endpoint": r.srv.URL, "bucket": "lake", "credentialProvider": provider})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.reg.Create(context.Background(), ws, "test", registry.CreateInput{
		ID: id, Kind: backend.KindS3, Config: cfg,
		Credentials: map[string]string{"accessKeyId": "fake-admin", "secretAccessKey": "not-a-real-secret"},
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *orphanRig) lease(t *testing.T, user string, expires time.Time) {
	t.Helper()
	if err := r.leases.Record(context.Background(), seaweedfslease.Lease{
		ID: "lease-" + user, Workspace: "ws1", BackendID: "lake", IAMUserName: user, ExpiresAt: expires, CreatedAt: r.now,
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *orphanRig) pass(t *testing.T) orphanResult {
	t.Helper()
	return r.sweep(context.Background())[strings.ToLower(r.srv.URL)]
}

func TestOrphanSweep_DeletesOnlyUnleasedMintedUsersPastGrace(t *testing.T) {
	r := newOrphanRig(t)
	orphan, live, expired, swept := mintedName(1), mintedName(2), mintedName(3), mintedName(4)
	for _, u := range []string{orphan, live, expired, swept, "admin", "booth-admin"} {
		r.srv.AddUser(u)
	}
	r.lease(t, live, r.now.Add(time.Hour))
	r.lease(t, expired, r.now.Add(-time.Minute)) // the lease sweep's job, not this one's
	r.lease(t, swept, r.now.Add(-time.Minute))
	if err := r.leases.MarkSwept(context.Background(), "lease-"+swept, r.now); err != nil {
		t.Fatal(err)
	}

	if res := r.pass(t); res.deleted != 0 || res.users != 4 || res.leased != 2 || res.inGrace != 2 {
		t.Fatalf("first pass = %+v, want 4 users, 2 leased, 2 in grace, none deleted", res)
	}
	r.now = r.now.Add(orphanGrace - time.Second)
	if res := r.pass(t); res.deleted != 0 {
		t.Fatalf("just inside grace = %+v, want nothing deleted", res)
	}
	r.now = r.now.Add(time.Second)
	if res := r.pass(t); res.deleted != 2 || res.failed != 0 {
		t.Fatalf("past grace = %+v, want the orphan and the swept leftover deleted", res)
	}

	// Users and Policies are sorted, and so is this.
	if got, want := r.srv.Users(), []string{"admin", live, expired, "booth-admin"}; !slices.Equal(got, want) {
		t.Errorf("users left = %v, want %v", got, want)
	}
	if got := r.srv.Policies(); !slices.Equal(got, r.srv.Users()) {
		t.Errorf("policies left = %v, want only those of the remaining users", got)
	}
}

func TestOrphanSweep_CapsDeletionsPerPass(t *testing.T) {
	r := newOrphanRig(t)
	for i := range orphanBatch + 5 {
		r.srv.AddUser(mintedName(i))
	}
	r.pass(t)
	r.now = r.now.Add(orphanGrace)
	if res := r.pass(t); res.deleted != orphanBatch || res.orphans != orphanBatch+5 {
		t.Fatalf("first pass = %+v, want the cap of %d deleted", res, orphanBatch)
	}
	if res := r.pass(t); res.deleted != 5 || len(r.srv.Users()) != 0 {
		t.Fatalf("second pass = %+v, want the remaining 5 deleted", res)
	}
}

type brokenLeases struct{ seaweedfslease.Store }

func (brokenLeases) UnsweptUserNames(context.Context, []string) (map[string]bool, error) {
	return nil, errors.New("injected lease-store failure")
}

func TestOrphanSweep_LeaseLookupFailureDeletesNothing(t *testing.T) {
	r := newOrphanRig(t)
	r.srv.AddUser(mintedName(1))
	r.pass(t)
	r.now = r.now.Add(time.Hour)
	r.deps.Leases = brokenLeases{r.leases}
	if res := r.pass(t); res.deleted != 0 || len(r.srv.Users()) != 1 {
		t.Fatalf("res = %+v, users = %v; want nothing deleted while leases can't be read", res, r.srv.Users())
	}
}

func TestOrphanSweep_FailedDeleteIsCountedAndRetried(t *testing.T) {
	r := newOrphanRig(t)
	r.srv.AddUser(mintedName(1))
	r.pass(t)
	r.now = r.now.Add(orphanGrace)
	r.srv.Fail("DeleteUser")
	if res := r.pass(t); res.failed != 1 || res.deleted != 0 {
		t.Fatalf("res = %+v, want one failure", res)
	}
	r.srv.Recover("DeleteUser")
	if res := r.pass(t); res.deleted != 1 {
		t.Fatalf("res = %+v, want the retry to succeed without a new grace period", res)
	}
}

// Backends sharing one server are swept once between them, and a backend using another
// credential provider is never asked about IAM users.
func TestOrphanSweep_EachServerOnceAndOnlySeaweedFS(t *testing.T) {
	r := newOrphanRig(t)
	r.register(t, "ws2", "same-server", "seaweedfs-iam")
	r.pass(t)
	if n := r.srv.Calls("ListUsers"); n != 1 {
		t.Errorf("ListUsers calls = %d, want 1 for two backends on one server", n)
	}

	minio := &orphanRig{srv: iamtest.New(t), reg: newTestRegistry(t)}
	minio.register(t, "ws1", "lake", "minio-admin")
	newOrphanSweeper(Deps{Leases: seaweedfslease.NewMemoryStore(), Registry: minio.reg}).sweep(context.Background())
	if n := minio.srv.Calls("ListUsers"); n != 0 {
		t.Errorf("ListUsers calls on a non-seaweedfs-iam backend = %d, want 0", n)
	}
}

// While a mint has the server, sweeps must not touch it; once it is done, the orphan goes.
// A lease that is only just expired gives way too.
func TestSweeps_GiveWayToMints(t *testing.T) {
	r := newOrphanRig(t)
	orphan, expired := mintedName(1), mintedName(2)
	r.srv.AddUser(orphan)
	r.srv.AddUser(expired)
	r.lease(t, expired, r.now.Add(orphanGrace-time.Minute))
	r.pass(t)
	r.now = r.now.Add(orphanGrace)
	r.passTimeout = 200 * time.Millisecond

	r.srv.Hang("CreateUser")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cfg := s3.Config{Endpoint: r.srv.URL, Bucket: "lake", CredentialProvider: s3.CredentialProviderSeaweedFSIAM}
		_, _ = cfg.MintScopedCredential(ctx, s3.Credentials{AccessKeyID: "fake-admin", SecretAccessKey: "not-a-real-secret"},
			s3.MintRequest{Path: "t1", Access: s3.AccessRead, TTL: time.Minute, RecordLease: func(context.Context, s3.SeaweedFSLease) error { return nil }})
	}()
	for deadline := time.Now().Add(5 * time.Second); r.srv.Calls("CreateUser") == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the mint never started")
		}
	}

	if res := r.pass(t); res.deleted != 0 || res.failed != 0 {
		t.Errorf("orphan pass during a mint = %+v, want nothing attempted", res)
	}
	if res := sweepOnce(context.Background(), r.deps); res.deferred != 1 || res.failed != 0 || res.swept != 0 {
		t.Errorf("lease sweep during a mint = %+v, want the lease deferred", res)
	}
	if n := r.srv.Calls("DeleteUser") + r.srv.Calls("DeleteUserPolicy") + r.srv.Calls("DeleteAccessKey"); n != 0 {
		t.Errorf("%d delete calls reached the server during a mint, want 0", n)
	}

	cancel()
	<-done
	if res := r.pass(t); res.deleted != 1 {
		t.Errorf("orphan pass after the mint = %+v, want the orphan deleted", res)
	}
	if res := sweepOnce(context.Background(), r.deps); res.swept != 1 {
		t.Errorf("lease sweep after the mint = %+v, want the lease swept", res)
	}
	if got := r.srv.Users(); len(got) != 0 {
		t.Errorf("users left = %v, want none", got)
	}
}
