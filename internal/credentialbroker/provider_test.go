package credentialbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/projectbooth/booth-storage/internal/backend"
	"github.com/projectbooth/booth-storage/internal/backend/s3"
	"github.com/projectbooth/booth-storage/internal/registry"
	"github.com/projectbooth/booth-storage/internal/seaweedfslease"
)

const testCredential = "bcbp.storage.test-mac-value"

func newTestRegistry(t *testing.T) *registry.Service {
	t.Helper()
	return registry.NewService(registry.NewMemoryStore(), registry.NewMemoryCredentials(), registry.FilesystemPolicy{})
}

// registerRawBackend writes a Record straight to a MemoryStore, bypassing the Service's own
// kind-specific config validation and filesystem allow-list gating — for setting up a
// registered *non*-s3 backend, whose config shape this test has no reason to construct
// correctly (only the provider's own kind check is under test).
func registerRawBackend(t *testing.T, store *registry.MemoryStore, workspace, id string, kind backend.Kind) {
	t.Helper()
	if err := store.Create(context.Background(), registry.Record{
		Workspace: workspace, ID: id, DisplayName: id, Kind: kind, Config: json.RawMessage(`{}`),
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func registerS3Backend(t *testing.T, reg *registry.Service, workspace, id string, cfg s3.Config, creds map[string]string) {
	t.Helper()
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Create(context.Background(), workspace, "tester", registry.CreateInput{
		ID: id, DisplayName: id, Kind: backend.KindS3, Config: cfgJSON, Credentials: creds,
	}); err != nil {
		t.Fatalf("registering backend: %v", err)
	}
}

// fixedMint returns a canned successful mint, recording the request it was called with.
func fixedMint(t *testing.T, want *s3.MintRequest) func(context.Context, s3.Config, s3.Credentials, s3.MintRequest) (s3.MintedCredential, error) {
	t.Helper()
	return func(_ context.Context, cfg s3.Config, admin s3.Credentials, req s3.MintRequest) (s3.MintedCredential, error) {
		if want != nil {
			*want = req
		}
		return s3.MintedCredential{
			AccessKeyID: "minted-access-key", SecretAccessKey: "minted-secret-key",
			Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket, KeyPrefix: "lake/table1", PathStyle: cfg.PathStyle,
			ExpiresAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC),
		}, nil
	}
}

func doRequest(t *testing.T, h http.Handler, credential string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, ProviderPath, bytes.NewReader(raw))
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestProvider_Authentication(t *testing.T) {
	reg := newTestRegistry(t)
	h := NewHandler(Deps{Credential: testCredential, Registry: reg})
	body := map[string]any{"kind": "s3", "access": "read", "ttlSeconds": 300, "scope": map[string]string{"backendId": "b1", "path": ""}, "requester": map[string]string{"subject": "job:1", "workspace": "acme", "role": "editor"}}

	cases := []struct {
		name       string
		credential string
		want       int
	}{
		{"no header", "", http.StatusUnauthorized},
		{"wrong credential", "not-the-real-one", http.StatusUnauthorized},
		{"correct credential but unregistered backend", testCredential, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, h, tc.credential, body)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d (body %s)", rec.Code, tc.want, rec.Body)
			}
		})
	}
}

// An unconfigured (empty) Credential must refuse every call, never match on an empty
// presented value — the "no meaningful unconfigured-so-allow state" the Deps doc promises.
func TestProvider_UnconfiguredCredentialRefusesEvenAnEmptyBearer(t *testing.T) {
	h := NewHandler(Deps{Credential: "", Registry: newTestRegistry(t)})
	req := httptest.NewRequest(http.MethodPost, ProviderPath, bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

// These cases are all rejected before any minting is attempted — several inside the handler
// itself, and "path traversal" one level down in the real s3.MintScopedCredential's own
// backend.CleanPrefix check (which runs before any network call), so this deliberately uses
// the real, non-stubbed Mint (Deps.Mint left nil) rather than a canned success: it proves
// these requests really can't reach a live backend, not just that a stub wasn't called.
func TestProvider_RequestValidation(t *testing.T) {
	reg := newTestRegistry(t)
	registerS3Backend(t, reg, "acme", "lake", s3.Config{Endpoint: "http://minio.storage.svc:9000", Bucket: "lake"}, map[string]string{s3.CredAccessKeyID: "admin", s3.CredSecretAccessKey: "adminsecret"})
	h := NewHandler(Deps{Credential: testCredential, Registry: reg})

	base := func() map[string]any {
		return map[string]any{"kind": "s3", "access": "read", "ttlSeconds": 300, "scope": map[string]string{"backendId": "lake", "path": "t1"}, "requester": map[string]string{"subject": "job:1", "workspace": "acme", "role": "editor"}}
	}

	cases := []struct {
		name    string
		mutate  func(map[string]any)
		want    int
		wantErr string
	}{
		{"unknown top-level field", func(b map[string]any) { b["extra"] = true }, http.StatusBadRequest, "invalid_request"},
		{"unrecognized kind", func(b map[string]any) { b["kind"] = "postgres" }, http.StatusUnprocessableEntity, "scope_not_supported"},
		{"bad access", func(b map[string]any) { b["access"] = "admin" }, http.StatusBadRequest, "invalid_request"},
		{"missing backendId", func(b map[string]any) { b["scope"] = map[string]string{"path": "t1"} }, http.StatusBadRequest, "bad_scope"},
		{"bad options value", func(b map[string]any) { b["options"] = map[string]string{"sessionToken": "sometimes"} }, http.StatusBadRequest, "invalid_request"},
		{"path traversal", func(b map[string]any) { b["scope"] = map[string]string{"backendId": "lake", "path": "../../etc"} }, http.StatusUnprocessableEntity, "scope_not_supported"},
		{"no such backend", func(b map[string]any) { b["scope"] = map[string]string{"backendId": "nope", "path": "t1"} }, http.StatusNotFound, "no_such_backend"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := base()
			tc.mutate(b)
			rec := doRequest(t, h, testCredential, b)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.want, rec.Body)
			}
			if tc.wantErr != "" {
				var got errorBody
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if got.Error != tc.wantErr {
					t.Errorf("error = %q, want %q", got.Error, tc.wantErr)
				}
			}
		})
	}
}

// scope/options are opaque per kind (contracts/credential-broker.md) — an extra field inside
// them (like the pre-ADR-0088 shape's nested "access", still present in some real requests
// during a client's own migration) must not fail decoding the way an unrecognized top-level
// field does.
func TestProvider_ExtraScopeFieldIsTolerated(t *testing.T) {
	reg := newTestRegistry(t)
	registerS3Backend(t, reg, "acme", "lake", s3.Config{Endpoint: "http://minio.storage.svc:9000", Bucket: "lake"}, map[string]string{s3.CredAccessKeyID: "admin", s3.CredSecretAccessKey: "adminsecret"})
	h := NewHandler(Deps{Credential: testCredential, Registry: reg, Mint: fixedMint(t, nil)})
	body := map[string]any{"kind": "s3", "access": "read", "ttlSeconds": 300, "scope": map[string]any{"backendId": "lake", "path": "t1", "access": "read"}, "requester": map[string]string{"subject": "job:1", "workspace": "acme", "role": "editor"}}
	rec := doRequest(t, h, testCredential, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
}

func TestProvider_NonS3BackendKindIsRefused(t *testing.T) {
	store := registry.NewMemoryStore()
	reg := registry.NewService(store, registry.NewMemoryCredentials(), registry.FilesystemPolicy{})
	registerRawBackend(t, store, "acme", "fs1", backend.KindFilesystem)
	h := NewHandler(Deps{Credential: testCredential, Registry: reg, Mint: fixedMint(t, nil)})
	body := map[string]any{"kind": "s3", "access": "read", "ttlSeconds": 300, "scope": map[string]string{"backendId": "fs1", "path": ""}, "requester": map[string]string{"subject": "job:1", "workspace": "acme", "role": "editor"}}
	rec := doRequest(t, h, testCredential, body)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
	}
	var got errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Error != "scope_not_supported" {
		t.Errorf("error = %q, want scope_not_supported", got.Error)
	}
}

// A refusal from the minting layer (ErrScopeNotSupported — e.g. an AWS-backed backend) is
// relayed as the contract's 422 scope_not_supported, never as a generic failure.
func TestProvider_MintRefusalIsRelayedAsScopeNotSupported(t *testing.T) {
	reg := newTestRegistry(t)
	registerS3Backend(t, reg, "acme", "aws1", s3.Config{Bucket: "prod"}, map[string]string{s3.CredAccessKeyID: "AKIA...", s3.CredSecretAccessKey: "secret"})
	h := NewHandler(Deps{Credential: testCredential, Registry: reg, Mint: func(context.Context, s3.Config, s3.Credentials, s3.MintRequest) (s3.MintedCredential, error) {
		return s3.MintedCredential{}, s3.ErrScopeNotSupported
	}})
	body := map[string]any{"kind": "s3", "access": "read", "ttlSeconds": 300, "scope": map[string]string{"backendId": "aws1", "path": ""}, "requester": map[string]string{"subject": "job:1", "workspace": "acme", "role": "editor"}}
	rec := doRequest(t, h, testCredential, body)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
	}
}

// A genuine infrastructure failure minting (MinIO unreachable, etc.) is a clean non-2xx the
// broker relays verbatim, never a 2xx with a dud credential.
func TestProvider_MintInfrastructureFailureIs502(t *testing.T) {
	reg := newTestRegistry(t)
	registerS3Backend(t, reg, "acme", "lake", s3.Config{Endpoint: "http://minio:9000", Bucket: "lake"}, map[string]string{s3.CredAccessKeyID: "a", s3.CredSecretAccessKey: "s"})
	h := NewHandler(Deps{Credential: testCredential, Registry: reg, Mint: func(context.Context, s3.Config, s3.Credentials, s3.MintRequest) (s3.MintedCredential, error) {
		return s3.MintedCredential{}, errTestNetwork
	}})
	body := map[string]any{"kind": "s3", "access": "readwrite", "ttlSeconds": 300, "scope": map[string]string{"backendId": "lake", "path": "t1"}, "requester": map[string]string{"subject": "job:1", "workspace": "acme", "role": "owner"}}
	rec := doRequest(t, h, testCredential, body)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body %s)", rec.Code, rec.Body)
	}
}

var errTestNetwork = errors.New("connection refused")

// The success response's exact shape — what booth-lakehouse's already-built client
// (client/src/booth_lakehouse/broker.py's _parse) requires field-for-field. Also verifies
// AllowSessionToken is derived correctly from options.sessionToken, and that the audit log
// records the issuance without ever including the minted secret.
func TestProvider_SuccessResponseShapeAndAudit(t *testing.T) {
	reg := newTestRegistry(t)
	registerS3Backend(t, reg, "acme", "lake", s3.Config{Endpoint: "http://minio.storage.svc:9000", Bucket: "lake", Prefix: "warehouses"}, map[string]string{s3.CredAccessKeyID: "admin", s3.CredSecretAccessKey: "adminsecret"})

	var gotReq s3.MintRequest
	var logBuf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logBuf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })

	h := NewHandler(Deps{Credential: testCredential, Registry: reg, Mint: fixedMint(t, &gotReq)})
	body := map[string]any{
		"kind": "s3", "access": "readwrite", "ttlSeconds": 120,
		"scope":     map[string]string{"backendId": "lake", "path": "ns1/t1"},
		"options":   map[string]string{"sessionToken": "forbidden"},
		"requester": map[string]string{"subject": "job:42", "workspace": "acme", "role": "owner"},
	}
	rec := doRequest(t, h, testCredential, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}

	if gotReq.Path != "ns1/t1" || gotReq.Access != "readwrite" || gotReq.AllowSessionToken {
		t.Errorf("mint request = %+v, want path=ns1/t1 access=readwrite AllowSessionToken=false", gotReq)
	}

	var resp map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"leaseId", "kind", "expiresAt", "scope", "credential"} {
		if _, ok := resp[field]; !ok {
			t.Errorf("response missing top-level field %q (body %s)", field, rec.Body)
		}
	}
	var scope map[string]any
	_ = json.Unmarshal(resp["scope"], &scope)
	if scope["backendId"] != "lake" || scope["path"] != "ns1/t1" || scope["access"] != "readwrite" {
		t.Errorf("scope echo = %+v, want backendId=lake path=ns1/t1 access=readwrite", scope)
	}
	var cred map[string]any
	_ = json.Unmarshal(resp["credential"], &cred)
	for _, field := range []string{"endpoint", "bucket", "pathStyle", "accessKeyId", "secretAccessKey"} {
		if _, ok := cred[field]; !ok {
			t.Errorf("credential missing field %q (body %s)", field, rec.Body)
		}
	}
	if _, ok := cred["sessionToken"]; ok {
		t.Errorf("credential has sessionToken even though none was minted and it was forbidden: %+v", cred)
	}
	if cred["accessKeyId"] != "minted-access-key" || cred["secretAccessKey"] != "minted-secret-key" {
		t.Errorf("credential = %+v, want the minted values, never the admin's own", cred)
	}

	logged := logBuf.String()
	if !strings.Contains(logged, "audit:") || !strings.Contains(logged, "job:42") {
		t.Errorf("no audit line for the issuance: %q", logged)
	}
	if strings.Contains(logged, "minted-secret-key") || strings.Contains(logged, "minted-access-key") {
		t.Fatalf("audit log leaked the minted credential value: %q", logged)
	}
}

// A full mint queue is a temporary condition, so it must be a 503 the sidecar retries, not
// a 4xx it treats as final.
func TestProvider_BusyIsServiceUnavailableWithRetryAfter(t *testing.T) {
	reg := newTestRegistry(t)
	registerS3Backend(t, reg, "acme", "lake", s3.Config{Endpoint: "http://seaweedfs.storage.svc:8333", Bucket: "lake", CredentialProvider: "seaweedfs-iam"},
		map[string]string{s3.CredAccessKeyID: "fake-admin", s3.CredSecretAccessKey: "not-a-real-secret"})
	h := NewHandler(Deps{Credential: testCredential, Registry: reg, Leases: seaweedfslease.NewMemoryStore(),
		Mint: func(context.Context, s3.Config, s3.Credentials, s3.MintRequest) (s3.MintedCredential, error) {
			return s3.MintedCredential{}, fmt.Errorf("waiting to mint: %w", s3.ErrSeaweedFSBusy)
		}})
	rec := doRequest(t, h, testCredential, map[string]any{
		"kind": "s3", "access": "read", "ttlSeconds": 120,
		"scope":     map[string]string{"backendId": "lake", "path": "ns1/t1"},
		"requester": map[string]string{"subject": "job:7", "workspace": "acme", "role": "owner"},
	})
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("status = %d, Retry-After = %q; want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
}

// The seaweedfs-iam mint path (internal/backend/s3) never knows about lease identity
// (lease ID, workspace, backend ID) — it calls req.RecordLease with only what it itself
// produced, and this handler is what fills in the rest before writing to Deps.Leases.
// This exercises that wiring directly, without a real seaweedfs-iam mint: Mint is faked
// to just invoke req.RecordLease itself, the same way the real seaweedfs-iam path would.
func TestProvider_RecordLeaseFillsIdentityAndWritesToLeaseStore(t *testing.T) {
	reg := newTestRegistry(t)
	registerS3Backend(t, reg, "acme", "lake", s3.Config{Endpoint: "http://seaweedfs.storage.svc:8333", Bucket: "lake", CredentialProvider: "seaweedfs-iam"},
		map[string]string{s3.CredAccessKeyID: "admin", s3.CredSecretAccessKey: "adminsecret"})

	leases := seaweedfslease.NewMemoryStore()
	expiresAt := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)
	h := NewHandler(Deps{Credential: testCredential, Registry: reg, Leases: leases,
		Mint: func(ctx context.Context, cfg s3.Config, admin s3.Credentials, req s3.MintRequest) (s3.MintedCredential, error) {
			if err := req.RecordLease(ctx, s3.SeaweedFSLease{
				IAMUserName: "booth-abc123", AccessKeyID: "AKIAABC123", Prefix: "ns1/t1", Access: req.Access,
				ExpiresAt: expiresAt, CreatedAt: expiresAt.Add(-time.Minute),
			}); err != nil {
				return s3.MintedCredential{}, err
			}
			return s3.MintedCredential{AccessKeyID: "AKIAABC123", SecretAccessKey: "secret", ExpiresAt: expiresAt}, nil
		}})

	body := map[string]any{
		"kind": "s3", "access": "read", "ttlSeconds": 120,
		"scope":     map[string]string{"backendId": "lake", "path": "ns1/t1"},
		"requester": map[string]string{"subject": "job:7", "workspace": "acme", "role": "owner"},
	}
	rec := doRequest(t, h, testCredential, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	var resp map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var leaseID string
	if err := json.Unmarshal(resp["leaseId"], &leaseID); err != nil || leaseID == "" {
		t.Fatalf("response leaseId = %q, %v", resp["leaseId"], err)
	}

	pending, err := leases.PendingSweep(context.Background(), expiresAt.Add(time.Hour), 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("PendingSweep = %+v, %v; want the one recorded lease", pending, err)
	}
	got := pending[0]
	if got.ID != leaseID {
		t.Errorf("recorded lease ID = %q, want the response's own leaseId %q", got.ID, leaseID)
	}
	if got.Workspace != "acme" || got.BackendID != "lake" || got.IAMUserName != "booth-abc123" ||
		got.AccessKeyID != "AKIAABC123" || got.Prefix != "ns1/t1" || got.Access != "read" || !got.ExpiresAt.Equal(expiresAt) {
		t.Errorf("recorded lease = %+v, want identity filled in from the request plus the mint path's own fields", got)
	}
}

// If no lease store is configured, the handler's RecordLease closure must itself refuse
// rather than silently succeed — mirrored by internal/backend/s3's own check that a nil
// RecordLease refuses before ever touching the network, but this is the handler's half
// of that contract: Deps.Leases == nil must still produce a real error when called.
func TestProvider_RecordLeaseWithoutLeaseStoreConfiguredFails(t *testing.T) {
	reg := newTestRegistry(t)
	registerS3Backend(t, reg, "acme", "lake", s3.Config{Endpoint: "http://seaweedfs.storage.svc:8333", Bucket: "lake", CredentialProvider: "seaweedfs-iam"},
		map[string]string{s3.CredAccessKeyID: "admin", s3.CredSecretAccessKey: "adminsecret"})

	h := NewHandler(Deps{Credential: testCredential, Registry: reg, // Leases left nil
		Mint: func(ctx context.Context, cfg s3.Config, admin s3.Credentials, req s3.MintRequest) (s3.MintedCredential, error) {
			return s3.MintedCredential{}, req.RecordLease(ctx, s3.SeaweedFSLease{IAMUserName: "booth-x", AccessKeyID: "AKIAX"})
		}})
	body := map[string]any{
		"kind": "s3", "access": "read", "ttlSeconds": 120,
		"scope":     map[string]string{"backendId": "lake", "path": "ns1/t1"},
		"requester": map[string]string{"subject": "job:7", "workspace": "acme", "role": "owner"},
	}
	rec := doRequest(t, h, testCredential, body)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body %s)", rec.Code, rec.Body)
	}
}

// ---- real SeaweedFS, exact request shapes of the three real callers ------------------
//
// Regression (booth-spark, 2026-10-16): a request shaped like Spark's planner
// (options.sessionToken "allowed") or the credential sidecars (no options at all) was
// refused by the seaweedfs-iam path's old AllowSessionToken gate — a bug gate 1 missed
// because it fetched its key straight from SeaweedFS, never through this broker. These
// tests send the three callers' exact wire shapes through the broker *handler* itself
// (Deps.Mint left nil, so the real s3.Config.MintScopedCredential runs, not a fake),
// against a real SeaweedFS server — the level the bug actually lived at, not just the
// provider's own unit tests (see internal/backend/s3/seaweedfs_iam_test.go for those).
// Needs BOOTH_TEST_SEAWEEDFS_ENDPOINT/BOOTH_TEST_SEAWEEDFS_ADMIN_ACCESS_KEY/
// BOOTH_TEST_SEAWEEDFS_ADMIN_SECRET_KEY (see hack/docker-compose.emulators.yml) and is
// skipped, not faked, without them.

type seaweedfsEnv struct {
	endpoint, adminAccess, adminSecret string
}

func requireSeaweedFS(t *testing.T) seaweedfsEnv {
	t.Helper()
	env := seaweedfsEnv{
		endpoint:    os.Getenv("BOOTH_TEST_SEAWEEDFS_ENDPOINT"),
		adminAccess: os.Getenv("BOOTH_TEST_SEAWEEDFS_ADMIN_ACCESS_KEY"),
		adminSecret: os.Getenv("BOOTH_TEST_SEAWEEDFS_ADMIN_SECRET_KEY"),
	}
	if env.endpoint == "" {
		if os.Getenv("BOOTH_TEST_REQUIRE_EMULATORS") == "1" {
			t.Fatal("BOOTH_TEST_REQUIRE_EMULATORS=1 but BOOTH_TEST_SEAWEEDFS_ENDPOINT is not set")
		}
		t.Skip("BOOTH_TEST_SEAWEEDFS_ENDPOINT not set; skipping SeaweedFS IAM tests (see hack/docker-compose.emulators.yml)")
	}
	return env
}

var seaweedfsBucketSeq int64

// newBucket creates a fresh bucket with the admin key — this package has no reason to
// construct a full s3.Backend, so it talks to the real server directly with minio-go,
// the same client the production s3 kind itself uses.
func (e seaweedfsEnv) newBucket(t *testing.T) string {
	t.Helper()
	seaweedfsBucketSeq++
	name := "broker-test-" + time.Now().Format("150405") + "-" + strconv.FormatInt(seaweedfsBucketSeq, 36)
	c, err := minio.New(strings.TrimPrefix(e.endpoint, "http://"), &minio.Options{
		Creds: credentials.NewStaticV4(e.adminAccess, e.adminSecret, ""), BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.MakeBucket(context.Background(), name, minio.MakeBucketOptions{}); err != nil {
		t.Fatalf("creating test bucket: %v", err)
	}
	t.Cleanup(func() { _ = c.RemoveBucket(context.Background(), name) })
	return name
}

// seaweedfsRequestBody builds one real caller's exact wire shape. opts is nil for the
// credential sidecars (which send no options field at all); non-nil carries a literal
// options.sessionToken value for Spark's planner ("allowed") or Lakekeeper
// ("forbidden").
func seaweedfsRequestBody(backendID string, opts map[string]string) map[string]any {
	b := map[string]any{
		"kind": "s3", "access": "readwrite", "ttlSeconds": 300,
		"scope":     map[string]string{"backendId": backendID, "path": "t1"},
		"requester": map[string]string{"subject": "job:1", "workspace": "acme", "role": "editor"},
	}
	if opts != nil {
		b["options"] = opts
	}
	return b
}

func newSeaweedFSProviderHandler(t *testing.T, env seaweedfsEnv, backendID, bucket string) http.Handler {
	t.Helper()
	reg := newTestRegistry(t)
	registerS3Backend(t, reg, "acme", backendID,
		s3.Config{Endpoint: env.endpoint, Bucket: bucket, PathStyle: true, CredentialProvider: "seaweedfs-iam"},
		map[string]string{s3.CredAccessKeyID: env.adminAccess, s3.CredSecretAccessKey: env.adminSecret})
	// Mint deliberately left nil: the default, real s3.Config.MintScopedCredential must
	// run, not a fake, or this would just be re-testing the handler's own plumbing again.
	return NewHandler(Deps{Credential: testCredential, Registry: reg, Leases: seaweedfslease.NewMemoryStore()})
}

// assertBareKeyIssued is the one assertion all three shapes share: a real, non-empty
// access key/secret pair, and never a session token (seaweedfs-iam has no such shape).
func assertBareKeyIssued(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	var resp map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var cred map[string]any
	_ = json.Unmarshal(resp["credential"], &cred)
	if s, _ := cred["accessKeyId"].(string); s == "" {
		t.Errorf("credential = %+v, want a real accessKeyId", cred)
	}
	if s, _ := cred["secretAccessKey"].(string); s == "" {
		t.Errorf("credential = %+v, want a real secretAccessKey", cred)
	}
	if _, ok := cred["sessionToken"]; ok {
		t.Errorf("credential has a sessionToken (%+v) — seaweedfs-iam never issues one", cred)
	}
}

// Spark's planner: options.sessionToken "allowed".
func TestProvider_SeaweedFSIAM_SparkPlannerShape_SessionTokenAllowed(t *testing.T) {
	env := requireSeaweedFS(t)
	bucket := env.newBucket(t)
	h := newSeaweedFSProviderHandler(t, env, "spark", bucket)
	rec := doRequest(t, h, testCredential, seaweedfsRequestBody("spark", map[string]string{"sessionToken": "allowed"}))
	assertBareKeyIssued(t, rec)
}

// The credential sidecars: no options field at all (also "allowed", the more
// permissive default — see s3Options' own doc comment).
func TestProvider_SeaweedFSIAM_SidecarShape_NoOptions(t *testing.T) {
	env := requireSeaweedFS(t)
	bucket := env.newBucket(t)
	h := newSeaweedFSProviderHandler(t, env, "spark", bucket)
	rec := doRequest(t, h, testCredential, seaweedfsRequestBody("spark", nil))
	assertBareKeyIssued(t, rec)
}

// Lakekeeper: options.sessionToken "forbidden" — already worked before the fix; kept
// here so all three real shapes are exercised at the same level, not just two of them.
func TestProvider_SeaweedFSIAM_LakekeeperShape_SessionTokenForbidden(t *testing.T) {
	env := requireSeaweedFS(t)
	bucket := env.newBucket(t)
	h := newSeaweedFSProviderHandler(t, env, "lake", bucket)
	rec := doRequest(t, h, testCredential, seaweedfsRequestBody("lake", map[string]string{"sessionToken": "forbidden"}))
	assertBareKeyIssued(t, rec)
}
