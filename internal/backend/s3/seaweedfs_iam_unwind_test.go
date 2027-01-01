package s3

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/projectbooth/booth-storage/internal/backend/s3/iamtest"
)

func fakeIAMMint(ctx context.Context, srv *iamtest.Server, record func(context.Context, SeaweedFSLease) error) error {
	cfg := Config{Endpoint: srv.URL, Bucket: "lake", CredentialProvider: CredentialProviderSeaweedFSIAM}
	_, err := cfg.MintScopedCredential(ctx, Credentials{AccessKeyID: "fake-admin", SecretAccessKey: "not-a-real-secret"},
		MintRequest{Path: "t1", Access: AccessRead, TTL: time.Minute, RecordLease: record})
	return err
}

// The 2026-11-25 homelab leak: a mint step outlasts the caller's deadline, and the
// cleanup then ran on that same dead context, so it never reached the server. Every step
// must leave nothing behind, including CreateUser, which can time out after the server
// has already created the user.
func TestMintSeaweedFSIAM_TimedOutStepLeavesNothingBehind(t *testing.T) {
	for _, step := range []string{"CreateUser", "PutUserPolicy", "CreateAccessKey", "RecordLease"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			srv := iamtest.New(t)
			record := func(context.Context, SeaweedFSLease) error { return nil }
			if step == "RecordLease" {
				record = func(ctx context.Context, _ SeaweedFSLease) error { <-ctx.Done(); return ctx.Err() }
			} else {
				srv.Hang(step)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()

			if err := fakeIAMMint(ctx, srv, record); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("mint error = %v, want the caller's deadline", err)
			}
			if srv.Calls("CreateUser") == 0 {
				t.Fatal("CreateUser never reached the server; this test proved nothing")
			}
			if got := srv.Users(); len(got) != 0 {
				t.Errorf("leaked IAM users: %v", got)
			}
			if got := srv.Policies(); len(got) != 0 {
				t.Errorf("leaked inline policies: %v", got)
			}
		})
	}
}

// A cleanup that fails must say so and name the user, without naming any credential. It
// must also leave the user in place when only the policy delete failed: with the user
// gone, nothing could ever remove the policy.
func TestMintSeaweedFSIAM_FailedUnwindIsLoggedAndLeftForTheSweep(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	srv := iamtest.New(t)
	srv.Fail("DeleteUserPolicy")
	recordErr := errors.New("injected lease-store failure")
	if err := fakeIAMMint(context.Background(), srv, func(context.Context, SeaweedFSLease) error { return recordErr }); !errors.Is(err, recordErr) {
		t.Fatalf("mint error = %v, want the record failure, not the cleanup's", err)
	}
	users := srv.Users()
	if len(users) != 1 {
		t.Fatalf("users = %v, want the one user left for the sweep", users)
	}
	if got := logged.String(); !strings.Contains(got, "WARN") || !strings.Contains(got, users[0]) {
		t.Errorf("log = %q, want a WARN line naming %s", got, users[0])
	}
	for _, secret := range []string{"not-a-real-secret", "fake-key-id"} {
		if strings.Contains(logged.String(), secret) {
			t.Errorf("log contains %q: %s", secret, logged.String())
		}
	}
}

func TestListSeaweedFSMintedUsers_MatchesOnlyMintedNames(t *testing.T) {
	srv := iamtest.New(t)
	minted := "booth-0c16429e-e248-446f-8aeb-f695a18a0cfc"
	for _, n := range []string{minted, "admin", "booth-admin", "booth-", minted + "-x", "x" + minted} {
		srv.AddUser(n)
	}
	cfg := Config{Endpoint: srv.URL, Bucket: "lake", CredentialProvider: CredentialProviderSeaweedFSIAM}
	got, others, err := ListSeaweedFSMintedUsers(context.Background(), cfg, Credentials{AccessKeyID: "fake-admin", SecretAccessKey: "not-a-real-secret"})
	if err != nil || len(got) != 1 || got[0] != minted || others != 5 {
		t.Fatalf("got %v, others=%d, err=%v; want only %s and 5 others", got, others, err, minted)
	}
}

// Against the real server: deleting a minted user must take its inline policy along.
// SeaweedFS's own DeleteUser does not, so every credential ever issued used to stay in
// policies.json. The policy store isn't readable through the API once the user is gone,
// but a policy stranded there shows up again on a new user of the same name. Also covers
// the orphan case, where the access key ID isn't known.
func TestDeleteSeaweedFSIAMLease_RealServerRemovesPolicyAndUnknownKey(t *testing.T) {
	env := requireSeaweedFS(t)
	bucket := env.newBucket(t)
	admin := Credentials{AccessKeyID: env.adminAccess, SecretAccessKey: env.adminSecret}
	cfg := Config{Endpoint: env.endpoint, Bucket: bucket, PathStyle: true, CredentialProvider: CredentialProviderSeaweedFSIAM}
	ctx := context.Background()

	var user string
	minted, err := cfg.MintScopedCredential(ctx, admin, MintRequest{
		Path: "t1", Access: AccessReadWrite, TTL: time.Minute,
		RecordLease: func(_ context.Context, l SeaweedFSLease) error { user = l.IAMUserName; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	put := func() error {
		c, err := minio.New(strings.TrimPrefix(env.endpoint, "http://"), &minio.Options{
			Creds: credentials.NewStaticV4(minted.AccessKeyID, minted.SecretAccessKey, ""), BucketLookup: minio.BucketLookupPath,
		})
		if err != nil {
			return err
		}
		_, err = c.PutObject(ctx, bucket, "t1/data.txt", strings.NewReader("hello"), 5, minio.PutObjectOptions{})
		return err
	}
	if err := put(); err != nil {
		t.Fatalf("PUT before the delete should work: %v", err)
	}
	if users, _, err := ListSeaweedFSMintedUsers(ctx, cfg, admin); err != nil || !slices.Contains(users, user) {
		t.Fatalf("ListSeaweedFSMintedUsers = %v, %v; want it to include %s", users, err, user)
	}

	if err := DeleteSeaweedFSIAMLease(ctx, cfg, admin, user, "", true); err != nil {
		t.Fatal(err)
	}
	if err := put(); err == nil {
		t.Error("the access key still works after its user was deleted")
	}

	client := env.iamClient(t, cfg)
	if _, err := client.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String(user)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = DeleteSeaweedFSIAMLease(ctx, cfg, admin, user, "", true) })
	pols, err := client.ListUserPolicies(ctx, &iam.ListUserPoliciesInput{UserName: aws.String(user)})
	if err != nil {
		t.Fatal(err)
	}
	if len(pols.PolicyNames) != 0 {
		t.Errorf("inline policies %v outlived their user", pols.PolicyNames)
	}
}
