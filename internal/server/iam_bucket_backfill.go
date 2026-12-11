package server

import (
	"context"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// bucketOwnerPolicies keeps the policy a user has on each bucket it owns.
type bucketOwnerPolicies interface {
	GrantBucketOwnerPolicy(bucketName, ownerType, ownerID string) error
	RecutBucketOwnerPolicies() (int, error)
	DeleteIAMInlinePolicy(ctx context.Context, targetType, targetID, name string) error
}

// backfillBucketOwnerPolicies writes the owner policy for every bucket that
// does not have one yet. Idempotent: the policy is upserted under a name
// derived from the bucket, so running it again rewrites the same row.
func (s *Server) backfillBucketOwnerPolicies(ctx context.Context) {
	policies, ok := s.authManager.(bucketOwnerPolicies)
	if !ok {
		return
	}
	buckets, err := s.bucketManager.ListBuckets(ctx, "")
	if err != nil {
		logrus.WithError(err).Warn("Could not list buckets to backfill their owner policies")
		return
	}

	written := 0
	for i := range buckets {
		if backfillBucketOwnerPolicy(policies, &buckets[i]) {
			written++
		}
	}
	if written > 0 {
		logrus.WithField("buckets", written).Info("Wrote owner policies for existing buckets")
	}

	// An owner policy holds what its owner holds on its bucket: those written
	// before gave everything, and are cut to that.
	changed, err := policies.RecutBucketOwnerPolicies()
	if err != nil {
		logrus.WithError(err).Warn("Could not cut every bucket owner policy to what its owner holds")
	}
	if changed > 0 {
		logrus.WithField("policies", changed).Info("Bucket owner policies cut to what their owners hold")
		s.afterIAMWrite(ctx)
	}
}

// backfillBucketOwnerPolicy writes b's owner policy, and reports whether it
// has one.
func backfillBucketOwnerPolicy(policies bucketOwnerPolicies, b *bucket.Bucket) bool {
	// A tenant-owned bucket has no owner policy by design: its tenant's
	// administrators already reach it through the tenant document.
	if b.OwnerType == "tenant" {
		return false
	}
	if b.OwnerID == "" {
		logrus.WithField("bucket", b.Name).
			Warn("Skipped owner policy backfill for bucket without an owner")
		return false
	}
	if err := policies.GrantBucketOwnerPolicy(b.Name, b.OwnerType, b.OwnerID); err != nil {
		logrus.WithError(err).WithField("bucket", b.Name).
			Warn("Could not write the owner policy for an existing bucket")
		return false
	}
	return true
}

// moveBucketOwnerPolicy moves a bucket's owner policy from its previous owner,
// "" for none, to its new one.
func (s *Server) moveBucketOwnerPolicy(ctx context.Context, bucketName, previous, owner string) error {
	policies, ok := s.authManager.(bucketOwnerPolicies)
	if !ok {
		return nil
	}
	if previous != "" && previous != owner {
		name := "owner-" + bucketName
		gone := s.iamAboutToDelete(ctx, cluster.EntityTypeIAMInlinePolicy,
			cluster.IAMInlinePolicyID(auth.IAMTargetUser, previous, name))
		if err := policies.DeleteIAMInlinePolicy(ctx, auth.IAMTargetUser, previous, name); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"bucket": bucketName, "previousOwner": previous,
			}).Warn("Could not remove the previous owner's policy")
		} else {
			s.recordIAMDeletions(ctx, gone)
		}
	}
	if err := policies.GrantBucketOwnerPolicy(bucketName, "user", owner); err != nil {
		return err
	}
	s.afterIAMWrite(ctx)
	return nil
}
