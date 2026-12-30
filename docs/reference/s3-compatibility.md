# S3 Compatibility

What MaxIOFS serves of the AWS S3 API, and where it differs from AWS. The
details of each operation are in the [API reference](api.md#s3-api-port-8080).

✅ supported · ⚠️ partial · ❌ not supported

## Buckets

| Area | | Operations and notes |
|------|---|----------------------|
| Buckets | ✅ | `CreateBucket`, `DeleteBucket`, `HeadBucket`, `ListBuckets`, `GetBucketLocation` |
| Versioning | ✅ | `Get`/`PutBucketVersioning`, `ListObjectVersions`; suspended versioning and the `null` version |
| Object Lock | ✅ | `Get`/`PutObjectLockConfiguration`; turned on for a bucket that exists once its versioning is enabled |
| Policies | ⚠️ | `Get`/`Put`/`DeleteBucketPolicy`, `GetBucketPolicyStatus`. Conditions on `aws:SourceIp`, `aws:SecureTransport`, `aws:Referer`, `s3:x-amz-acl`, `s3:x-amz-grant-*`, `s3:RequestObjectTag/<key>`, `s3:RequestObjectTagKeys`, `s3:ExistingObjectTag/<key>`, `s3:x-amz-server-side-encryption`, `s3:x-amz-server-side-encryption-customer-algorithm`, `s3:x-amz-storage-class`, `s3:x-amz-copy-source`, `s3:x-amz-metadata-directive` and `s3:prefix`, `IfExists`, `Null`, `ForAnyValue:` and `ForAllValues:` operators; a policy with another key is refused (`MalformedPolicy`) |
| ACLs and ownership | ✅ | Canned ACLs, `x-amz-grant-*` headers and grants in XML; `Get`/`PutBucketAcl`, `Get`/`Put`/`DeleteBucketOwnershipControls` |
| Block Public Access | ✅ | `Get`/`Put`/`DeletePublicAccessBlock` |
| CORS | ✅ | `Get`/`Put`/`DeleteBucketCors` |
| Tagging | ✅ | `Get`/`Put`/`DeleteBucketTagging` |
| Lifecycle | ✅ | `Get`/`Put`/`DeleteBucketLifecycleConfiguration`: expiration, transitions, noncurrent versions, incomplete uploads |
| Default encryption | ⚠️ | `Get`/`Put`/`DeleteBucketEncryption`. Every object is encrypted with MaxIOFS's keys (`AES256`). `aws:kms` is accepted, but there is no KMS |
| Notifications | ⚠️ | `Get`/`PutBucketNotificationConfiguration`. The `Topic`, `Queue` or `CloudFunction` of a configuration is the `http` or `https` URL events are posted to; an SNS, SQS or Lambda ARN is refused |
| Website | ✅ | `Get`/`Put`/`DeleteBucketWebsite`, served at `{bucket}.{website_hostname}` |
| Access logging | ✅ | `Get`/`PutBucketLogging`, delivered to a bucket of the same tenant |
| Inventory | ⚠️ | `Get`/`Put`/`Delete`/`ListBucketInventoryConfigurations`; one configuration for each bucket; reports in CSV or JSON, not ORC or Parquet |
| Replication | ❌ | `PutBucketReplication` answers `501 NotImplemented`; `GetBucketReplication`, not found. Replication to any S3 endpoint is set in the console |
| Transfer Acceleration | ❌ | `GetBucketAccelerateConfiguration` answers it is off; `PutBucketAccelerateConfiguration` is accepted and does nothing |
| Requester Pays | ❌ | `GetBucketRequestPayment` answers `BucketOwner`; `PutBucketRequestPayment` is accepted and does nothing |
| Analytics, metrics, Intelligent-Tiering and S3 Metadata configurations | ❌ | `501 NotImplemented` |

## Objects

| Area | | Operations and notes |
|------|---|----------------------|
| Read and write | ✅ | `GetObject`, `PutObject`, `HeadObject`, `DeleteObject`, `DeleteObjects`, `CopyObject`; ranges, `partNumber` reads, conditional reads, writes and deletes |
| Multipart uploads | ✅ | `CreateMultipartUpload`, `UploadPart`, `UploadPartCopy`, `CompleteMultipartUpload`, `AbortMultipartUpload`, `ListParts`, `ListMultipartUploads` |
| Listing | ✅ | `ListObjects`, `ListObjectsV2`, `ListObjectVersions` |
| Attributes | ✅ | `GetObjectAttributes` |
| Tagging and ACLs | ✅ | `Get`/`Put`/`DeleteObjectTagging`, `Get`/`PutObjectAcl` |
| Retention and legal hold | ✅ | `Get`/`PutObjectRetention`, `Get`/`PutObjectLegalHold`, governance bypass |
| Checksums | ✅ | CRC32, CRC32C, CRC64NVME, SHA1 and SHA256, in a header or in the trailer of an aws-chunked body; `COMPOSITE` and `FULL_OBJECT` on multipart uploads |
| SSE-C | ✅ | Over HTTPS, in a bucket that allows it, as in AWS |
| Storage classes | ⚠️ | Every S3 class is taken and listed; in a cluster a class can live on nodes of its own. `GLACIER` and `DEEP_ARCHIVE` objects are read without a restore; `RestoreObject` is accepted |
| S3 Select | ⚠️ | CSV, JSON Lines and Parquet in; CSV and JSON out. SQL by SQLite, `SELECT` only |
| Torrent | ❌ | `501 NotImplemented` |

## Access

| Area | | Operations and notes |
|------|---|----------------------|
| Signatures | ✅ | SigV4, and SigV2 for permanent credentials |
| Presigned URLs and POST forms | ✅ | |
| STS | ✅ | `GetSessionToken`, `AssumeRole`, `AssumeRoleWithWebIdentity`, `AssumeRoleWithLDAPIdentity` |
| IAM API | ⚠️ | Users, access keys, managed and inline policies, roles ([actions](api.md#aws-iam-protocol)). Groups are managed in the console. An identity policy with `Condition` is refused |
| Addressing | ✅ | Path style and virtual-hosted style |

## Not available

- AWS KMS keys: SSE-KMS and DSSE-KMS.
- Access Points, Multi-Region Access Points and Object Lambda.
- Directory buckets (S3 Express One Zone) and S3 Tables.
- Batch Operations and Storage Lens.

## Differences from AWS

- Bucket names are unique across all tenants, as across all AWS accounts.
- Every object is encrypted at rest. `GetBucketEncryption` answers `AES256`
  for a bucket without a configuration of its own.
- The region is `us-east-1`.
- `GLACIER` and `DEEP_ARCHIVE` objects are read at once, without a restore.
- MaxIOFS answers Veeam's Smart Object Storage API (SOSAPI): see
  [Veeam](../integrations/veeam.md).
