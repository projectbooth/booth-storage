package s3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/google/uuid"
)

// ADR 0118: SeaweedFS is the homelab S3 store; booth-storage mints scoped IAM keys for
// it rather than using STS (docs/design-seaweedfs-provider.md). SeaweedFS's embedded IAM
// API is served on the same port as its S3 API (confirmed by both prior spikes,
// docs/design-homelab-warehouse-store.md and docs/design-seaweedfs-iam-spike.md), so this
// file reuses cfg.hostAndTLS() exactly as the MinIO admin path does, just pointed at an
// IAM-shaped AWS SDK client instead of madmin.

// defaultSeaweedFSLeaseTTL is used only when a mint request carries no usable TTL at all
// (the broker always sets one — ADR 0088's 5-minute default — so this is a defensive
// floor against a degenerate zero/negative value, not a real capability limit the way
// MinIO's 15-minute service-account minimum is: the seaweedfs-iam path has no such floor
// and otherwise honors req.TTL exactly, per the design note).
const defaultSeaweedFSLeaseTTL = 5 * time.Minute

// seaweedfsUnwindTimeout bounds undoing one failed mint. It is separate from the mint's
// own deadline, which has usually just expired when an unwind is needed. A variable only so
// tests needn't wait this long.
var seaweedfsUnwindTimeout = 30 * time.Second

// slowMintThreshold is when a mint gets its own warning: a third of booth-core's 30s
// deadline, and well above a healthy mint, so it shows before mints start being cancelled.
const slowMintThreshold = 10 * time.Second

// seaweedfsPolicyName is the one inline policy every minted user gets.
const seaweedfsPolicyName = "scope"

// mintedUserRE matches exactly the user names mintSeaweedFSIAM creates, so the orphan
// sweep can never select an identity somebody else made.
var mintedUserRE = regexp.MustCompile(`^booth-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// seaweedfsIAMClient builds an AWS IAM client pointed at this backend's own S3/IAM
// endpoint, authenticated as admin. Credentials are supplied directly (never resolved
// from the environment or a shared config file) so this never picks up unrelated
// ambient AWS credentials on the host running this process.
func (cfg Config) seaweedfsIAMClient(admin Credentials) (*iam.Client, error) {
	host, secure, err := cfg.hostAndTLS()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrScopeNotSupported, err)
	}
	scheme := "http"
	if secure {
		scheme = "https"
	}
	endpoint := scheme + "://" + host
	awsCfg := aws.Config{
		Region:      "us-east-1", // SeaweedFS ignores this; the SDK requires a non-empty value
		Credentials: awscreds.NewStaticCredentialsProvider(admin.AccessKeyID, admin.SecretAccessKey, ""),
	}
	return iam.NewFromConfig(awsCfg, func(o *iam.Options) {
		o.BaseEndpoint = aws.String(endpoint)
	}), nil
}

// mintSeaweedFSIAM mints an ephemeral IAM user, attaches a policy scoped to keyPrefix,
// and issues that user's one access key — a genuine bare access-key/secret-key pair with
// no session token and no Expiration field (confirmed by both prior spikes). The lease
// is recorded via req.RecordLease before this returns; any failure after the user is
// created unwinds it rather than leaving an unsweepable credential live on SeaweedFS.
// A mint that could not be unwound is left for the orphan sweep (internal/seaweedfssweep).
func (cfg Config) mintSeaweedFSIAM(ctx context.Context, admin Credentials, req MintRequest, keyPrefix string) (MintedCredential, error) {
	if req.RecordLease == nil {
		return MintedCredential{}, fmt.Errorf("%w: no lease recorder configured for the seaweedfs-iam credential path", ErrScopeNotSupported)
	}
	client, err := cfg.seaweedfsIAMClient(admin)
	if err != nil {
		return MintedCredential{}, err
	}

	// Before anything is created: a request refused or cancelled here leaves nothing behind.
	// The turn is held through any unwind below, which is IAM work like the rest.
	queued := time.Now()
	release, err := cfg.iamQueue().wait(ctx)
	if err != nil {
		return MintedCredential{}, fmt.Errorf("waiting to mint: %w", err)
	}
	defer release()

	username := "booth-" + uuid.NewString()
	started := time.Now()
	minted, err := cfg.createSeaweedFSUser(ctx, client, username, req, keyPrefix)
	logMint(cfg.Bucket, username, started.Sub(queued), time.Since(started), err)
	return minted, err
}

// logMint writes one line per mint that got its turn, plus a warning if it was slow. took
// covers everything done while holding the turn, so for a failed mint it includes the
// cleanup.
func logMint(bucket, username string, queueWait, took time.Duration, err error) {
	result := "ok"
	if err != nil {
		result = "failed"
	}
	queueWait, took = queueWait.Round(time.Millisecond), took.Round(time.Millisecond)
	log.Printf("INFO: seaweedfs mint bucket=%s user=%s result=%s queue_wait=%s took=%s", bucket, username, result, queueWait, took)
	if took > slowMintThreshold {
		log.Printf("WARN: seaweedfs mint slow bucket=%s user=%s took=%s threshold=%s", bucket, username, took, slowMintThreshold)
	}
}

// createSeaweedFSUser does the minting itself. The caller holds the server's turn.
func (cfg Config) createSeaweedFSUser(ctx context.Context, client *iam.Client, username string, req MintRequest, keyPrefix string) (MintedCredential, error) {
	if _, err := client.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String(username)}); err != nil {
		// A timeout here doesn't mean the user wasn't created, only that we never heard.
		unwindSeaweedFSMint(ctx, client, username, "")
		return MintedCredential{}, fmt.Errorf("creating seaweedfs iam user: %w", err)
	}

	pol, err := json.Marshal(scopedPolicy(cfg.Bucket, keyPrefix, req.Access))
	if err != nil {
		unwindSeaweedFSMint(ctx, client, username, "")
		return MintedCredential{}, fmt.Errorf("building scoped policy: %w", err)
	}
	// scopedPolicy's action list (s3:GetObject, plus s3:PutObject/s3:DeleteObject/
	// s3:AbortMultipartUpload for readwrite) never includes s3:ListMultipartUploadParts —
	// SeaweedFS rejects that action with MalformedPolicyDocument (coordinator ruling,
	// 2026-10-16) — see TestScopedPolicy_NeverListsMultipartUploadParts.
	if _, err := client.PutUserPolicy(ctx, &iam.PutUserPolicyInput{
		UserName: aws.String(username), PolicyName: aws.String(seaweedfsPolicyName), PolicyDocument: aws.String(string(pol)),
	}); err != nil {
		unwindSeaweedFSMint(ctx, client, username, "")
		return MintedCredential{}, fmt.Errorf("attaching scoped policy: %w", err)
	}

	created, err := client.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String(username)})
	if err != nil {
		unwindSeaweedFSMint(ctx, client, username, "")
		return MintedCredential{}, fmt.Errorf("creating seaweedfs iam access key: %w", err)
	}
	accessKeyID := aws.ToString(created.AccessKey.AccessKeyId)
	secretAccessKey := aws.ToString(created.AccessKey.SecretAccessKey)

	ttl := req.TTL
	if ttl <= 0 {
		ttl = defaultSeaweedFSLeaseTTL
	}
	now := time.Now()
	expiry := now.Add(ttl)

	if err := req.RecordLease(ctx, SeaweedFSLease{
		IAMUserName: username, AccessKeyID: accessKeyID, Prefix: keyPrefix, Access: req.Access,
		ExpiresAt: expiry, CreatedAt: now,
	}); err != nil {
		unwindSeaweedFSMint(ctx, client, username, accessKeyID)
		return MintedCredential{}, fmt.Errorf("recording seaweedfs lease (mint undone): %w", err)
	}

	return MintedCredential{
		AccessKeyID: accessKeyID, SecretAccessKey: secretAccessKey,
		Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket, KeyPrefix: keyPrefix, PathStyle: cfg.PathStyle,
		ExpiresAt: expiry,
	}, nil
}

// unwindSeaweedFSMint removes whatever a failed mint left behind. It keeps ctx's values
// but not its deadline or cancellation: the usual reason to be here is that ctx just
// expired, and cleaning up on a dead context does nothing (the 2026-11-25 leak).
func unwindSeaweedFSMint(ctx context.Context, client *iam.Client, username, accessKeyID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), seaweedfsUnwindTimeout)
	defer cancel()
	if err := deleteSeaweedFSIAMUser(ctx, client, username, accessKeyID); err != nil {
		log.Printf("WARN: seaweedfs mint cleanup failed user=%s (left for the orphan sweep): %v", username, err)
	}
}

// deleteSeaweedFSIAMUser removes a minted user, its access key and its inline policy.
//
// The policy has to go before the user. SeaweedFS's DeleteUser leaves the inline policy
// in /etc/iam/policies.json, and DeleteUserPolicy is refused once the user is gone, so
// the other order strands it there for good, and every later policy write rewrites that
// whole file. For the same reason a failed step stops here: the user that is still there
// is what lets a later attempt finish the job.
//
// The key goes first so the credential stops working even if the rest fails.
// accessKeyID may be "" when it isn't known; SeaweedFS's DeleteUser drops a user's keys
// with it.
//
// "No such user" is success at every step: an earlier attempt may have got this far.
func deleteSeaweedFSIAMUser(ctx context.Context, client *iam.Client, username, accessKeyID string) error {
	if accessKeyID != "" {
		if _, err := client.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{UserName: aws.String(username), AccessKeyId: aws.String(accessKeyID)}); err != nil && !isNoSuchEntity(err) {
			return fmt.Errorf("deleting seaweedfs iam access key: %w", err)
		}
	}
	if _, err := client.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{UserName: aws.String(username), PolicyName: aws.String(seaweedfsPolicyName)}); err != nil && !isNoSuchEntity(err) {
		return fmt.Errorf("deleting seaweedfs iam user policy: %w", err)
	}
	if _, err := client.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String(username)}); err != nil && !isNoSuchEntity(err) {
		return fmt.Errorf("deleting seaweedfs iam user: %w", err)
	}
	return nil
}

// DeleteSeaweedFSIAMLease removes one previously minted IAM user with its key and policy:
// the sweeper's own cleanup call (internal/seaweedfssweep). accessKeyID is "" for an
// orphan, whose key was never recorded. Idempotent, since a previous sweep may have
// deleted this lease's SeaweedFS state already and crashed before marking it swept.
//
// It gives way to mints, returning ErrSeaweedFSBusy if one is running or waiting. With
// urgent set it queues alongside them instead.
func DeleteSeaweedFSIAMLease(ctx context.Context, cfg Config, admin Credentials, iamUserName, accessKeyID string, urgent bool) error {
	client, err := cfg.seaweedfsIAMClient(admin)
	if err != nil {
		return err
	}
	var release func()
	if urgent {
		release, err = cfg.iamQueue().wait(ctx)
	} else {
		release, err = cfg.iamQueue().yield()
	}
	if err != nil {
		return err
	}
	defer release()
	return deleteSeaweedFSIAMUser(ctx, client, iamUserName, accessKeyID)
}

// ListSeaweedFSMintedUsers returns the name of every IAM user on cfg's server that this
// module minted (booth-<uuid>), and how many other users there are. SeaweedFS reports no
// creation date for a user, so neither does this.
func ListSeaweedFSMintedUsers(ctx context.Context, cfg Config, admin Credentials) (minted []string, others int, err error) {
	client, err := cfg.seaweedfsIAMClient(admin)
	if err != nil {
		return nil, 0, err
	}
	for pages := iam.NewListUsersPaginator(client, &iam.ListUsersInput{}); pages.HasMorePages(); {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, 0, fmt.Errorf("listing seaweedfs iam users: %w", err)
		}
		for _, u := range page.Users {
			if name := aws.ToString(u.UserName); mintedUserRE.MatchString(name) {
				minted = append(minted, name)
			} else {
				others++
			}
		}
	}
	return minted, others, nil
}

func isNoSuchEntity(err error) bool {
	var nse *types.NoSuchEntityException
	return errors.As(err, &nse)
}
