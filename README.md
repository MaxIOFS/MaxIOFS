<div align="center">

# MaxIOFS

**Self-hosted S3-compatible object storage — single binary, batteries included**

[![Build](https://github.com/MaxioFS/MaxioFS/actions/workflows/main.yml/badge.svg)](https://github.com/MaxioFS/MaxioFS/actions/workflows/main.yml)
[![Version](https://img.shields.io/badge/version-1.13.0-blue)](https://github.com/MaxioFS/MaxioFS/releases/tag/v1.13.0)
[![Docker Pulls](https://img.shields.io/docker/pulls/maxiofs/maxiofs?logo=docker&logoColor=white)](https://hub.docker.com/r/maxiofs/maxiofs)
[![Downloads](https://img.shields.io/github/downloads/MaxIOFS/MaxIOFS/total)](https://github.com/MaxIOFS/MaxIOFS/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-green)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.27+-00ADD8?logo=go)](https://go.dev)
[![S3 Compatible](https://img.shields.io/badge/S3-100%25%20compatible-orange)](https://docs.maxiofs.com/reference/api/)

[Quick Start](#-quick-start) · [Documentation](https://docs.maxiofs.com/) · [Changelog](CHANGELOG.md) · [Website](https://maxiofs.com)

<br/>

<a href="https://www.paypal.com/donate/?hosted_button_id=JN4GCXUFVPT52">
  <img src="https://www.paypalobjects.com/en_US/i/btn/btn_donate_LG.gif" alt="Donate with PayPal"/>
</a>

</div>

---

MaxIOFS is a high-performance, S3-compatible object storage server written in Go. It ships as a **single binary** with an embedded React web console, a Pebble LSM-tree metadata engine, and native multi-tenancy — no external databases, no separate console process, no cloud account required.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/screenshots/dashboard-dark.png">
    <img src="docs/assets/screenshots/dashboard-light.png" alt="MaxIOFS web console: the dashboard, with buckets, objects, storage used and system health" width="900">
  </picture>
</p>

## Why MaxIOFS?

Most S3-compatible servers give you object storage. MaxIOFS gives you object storage **plus** everything a real deployment needs out of the box: user management, multi-tenancy, SSO, audit logs, background integrity verification, and a full web console — all in one binary of about 45 MB.

<table>
  <tr>
    <td width="50%">
      <picture>
        <source media="(prefers-color-scheme: dark)" srcset="docs/assets/screenshots/bucket-objects-dark.png">
        <img src="docs/assets/screenshots/bucket-objects-light.png" alt="MaxIOFS web console: the objects of a bucket">
      </picture>
    </td>
    <td width="50%">
      <picture>
        <source media="(prefers-color-scheme: dark)" srcset="docs/assets/screenshots/metrics-dark.png">
        <img src="docs/assets/screenshots/metrics-light.png" alt="MaxIOFS web console: the metrics dashboard">
      </picture>
    </td>
  </tr>
  <tr>
    <td align="center"><sub>Object browser: folders, uploads, versions and sharing</sub></td>
    <td align="center"><sub>Metrics: system, storage and requests, live and historical</sub></td>
  </tr>
</table>

More screens in the [console guide](https://docs.maxiofs.com/console/).

---

## How MaxIOFS compares

> Honest comparison — no marketing claims. Choose based on your actual requirements.
>
> **AIStor** is MinIO's product; MinIO Community Edition is no longer maintained,
> so AIStor is the MinIO compared here. Its **Free** tier has no capacity limit
> and no cost, but runs on a single node and needs a licence file; multi-node,
> high availability and replication are **Enterprise**. **Garage** is a
> lightweight store for geo-distributed clusters. **Ceph** is compared through
> its S3 gateway (RGW).

| Feature | MaxIOFS | AIStor | Garage | Ceph (RGW) |
|---------|---------|--------|--------|------------|
| **Licence** | MIT — use, modify and redistribute freely | Proprietary; licence file required, no redistribution | AGPL-3.0 | LGPL |
| **Deployment** | Single binary, zero dependencies | Single binary + licence file | Single binary | Monitors, managers, OSDs and RGW daemons, usually through cephadm or Rook |
| **Multi-node cluster / HA** | ✅ Up to 10 nodes tested; 1 to 3 copies of each object, on the nodes with the most free space | ⚠️ Paid tiers only (Enterprise Lite below 400 TiB, Enterprise); Free is single node | ✅ Copies spread across zones (sites) | ✅ Hundreds of nodes |
| **Erasure coding** | ✅ Reed-Solomon parity across nodes, 1 parity shard up to 4 nodes, 2 from 5 | ✅ Free: across one node's drives; paid tiers: across nodes | ❌ Replication only | ✅ |
| **Replication to another site or S3 endpoint** | ✅ AWS S3, any S3-compatible endpoint, or another MaxIOFS (realtime, scheduled, batch) | ✅ Active-active, site, bucket and batch | ❌ No replication API | ✅ Between multisite zones; the cloud sync module pushes to any S3 endpoint, one way |
| **Tiering** (lifecycle transitions to colder storage) | ✅ Storage classes on groups of nodes, each with its own copies or parity; lifecycle transitions move objects to them | ✅ Lifecycle transitions to remote tiers | ❌ | ✅ Storage classes and cloud transition |
| **Native multi-tenancy** | ✅ Isolated tenants with quotas, per-tenant users and keys | ❌ Separate deployments per tenant | ❌ | ✅ RGW tenants |
| **Access control** | ✅ AWS IAM protocol — users, versioned policies, roles, `AssumeRole`; bucket policies and ACLs | ✅ IAM-style policies | ⚠️ Per-access-key-per-bucket permissions; no bucket policies or ACLs | ✅ Users, bucket and user policies, roles, ACLs |
| **STS temporary credentials** | ✅ `GetSessionToken`, `AssumeRole`, LDAP and OIDC federation | ✅ | ❌ | ✅ |
| **Web console** | ✅ Embedded | ✅ | ❌ CLI and admin API; third-party web UIs | ✅ Ceph Dashboard |
| **SSO / identity providers** | ✅ LDAP/AD and OAuth2/OIDC, auto-provisioning, group mappings; Auto Sync reads LDAP, Keycloak, Google Workspace and Microsoft tenants every hour | ✅ LDAP and OIDC | ❌ | ✅ LDAP, Keystone, OIDC |
| **Versioning** | ✅ | ✅ | ❌ | ✅ |
| **Object Lock / WORM** | ✅ COMPLIANCE + GOVERNANCE, legal hold, Veeam B&R validated | ✅ | ❌ | ✅ |
| **Lifecycle rules** | ✅ Expiration of objects and noncurrent versions, expired delete markers, incomplete uploads; transitions to storage classes | ✅ Expiration and transitions | ⚠️ Expiration and incomplete uploads only | ✅ Including transitions |
| **Bucket notifications** | ✅ Webhook | ✅ Webhook, Kafka, NATS, Redis and more | ❌ | ✅ HTTP, Kafka, AMQP |
| **Static website hosting** | ✅ Index and error documents, routing rules | ✅ | ⚠️ Index and error documents, routing rules; no `RedirectAllRequestsTo` | ✅ |
| **S3 Select** | ✅ SQL on CSV, JSON, Parquet | ✅ | ❌ | ✅ CSV, JSON, Parquet |
| **Encryption at rest** | ✅ Always on: AES-256-GCM envelope, per-object keys, KEK rotation, recovery bundle; SSE-C | ✅ SSE-S3, SSE-KMS, SSE-C | ⚠️ SSE-C only; disk encryption recommended | ✅ SSE-S3, SSE-KMS, SSE-C |
| **Background integrity check** | ✅ Scrubber recomputes the MD5 of every version, multipart objects included; corruption raises an alert | ✅ Bitrot detection and healing | ✅ Data scrub | ✅ Deep scrub |
| **Audit logging** | ✅ 70+ event types, console viewer, CSV export, syslog | ✅ Webhook | — | ✅ Operations log |
| **Metrics** | ✅ Prometheus (bearer token), Grafana dashboard | ✅ Prometheus | ✅ Prometheus | ✅ Prometheus |
| **Support** | Community; [paid support](#support) from the author | Free: community; Enterprise Lite: basic SUBNET; Enterprise: 24/7, SLA under 4 h | Community | Community; commercial vendors |
| **Target scale** | Single node to a 10-node cluster | Free: one node; Enterprise Lite: below 400 TiB; Enterprise: unlimited | Small to medium clusters across sites | Large clusters, petabytes and beyond |

**Use MaxIOFS when:** you want one binary with the console, multi-tenancy, SSO,
IAM, Object Lock and replication included, on one node or a few, without a
licence fee. MIT also lets you modify and redistribute it.

**Use AIStor when:** one machine is enough and you want erasure coding across its
drives (Free), or you need petabyte-scale clusters, tiering and a support SLA
(Enterprise). You accept a proprietary licence.

**Use Garage when:** you spread a small cluster over several sites with slow or
unreliable links, on modest hardware, and do not need versioning, Object Lock,
bucket policies or server-side encryption.

**Use Ceph when:** you need large scale, hundreds of nodes and petabytes, or
block and file storage next to object storage, and you have the people to run a
Ceph cluster.

---

## Features

<details>
<summary><strong>S3 API</strong></summary>

What is supported, partial or missing: [S3 Compatibility](https://docs.maxiofs.com/reference/s3-compatibility/).

- Core operations: PUT, GET, DELETE, HEAD, LIST (objects and buckets)
- Multipart uploads with spec-compliant ETag (`hex(MD5(raw_binary_parts))-N`)
- Checksums — CRC32, CRC32C, CRC64NVME, SHA-1 and SHA-256, checked on every write and part, kept and returned; `COMPOSITE` and `FULL_OBJECT` on multipart uploads, as in AWS
- Presigned URLs for any request — Signature V4 and V2
- POST presigned URLs — HTML form upload with POST policy validation (expiration, conditions, content-length-range) and `${filename}` in the key
- Bucket versioning with delete markers
- Object Lock — COMPLIANCE and GOVERNANCE modes, legal hold, per-version enforcement; turned on for a new bucket or one that exists; retention and legal hold sent with a PUT are stored in the same metadata write as the object
- Bucket policies — evaluated with the caller's IAM policies, AWS-style; `"*"` grants requests without credentials; conditions on the client (address, TLS, `Referer`), the ACL, tags, encryption and copy source of a write, the tags an object has and the prefix of a listing
- CORS — stored and enforced on actual requests, OPTIONS preflight handled before auth
- Lifecycle rules — expiration of objects, noncurrent versions, expired delete markers and incomplete uploads; `Transition` and `NoncurrentVersionTransition` to storage classes; filters by prefix, tags and size
- Object tagging, object ACLs, bucket tagging
- Bucket notifications — webhook dispatch after PutObject, DeleteObject, CopyObject, CompleteMultipartUpload
- Static website hosting — subdomain routing, index document, error document, routing rules
- Replication — to AWS S3, any S3-compatible endpoint, or other MaxIOFS instances (realtime, scheduled, batch)
- Server-side encryption (SSE-S3 / AES256) — per-bucket configuration via `GetBucketEncryption`/`PutBucketEncryption`, `x-amz-server-side-encryption` response headers on GET/PUT/HEAD
- SSE-C — keys sent by the client with each request, over HTTPS; blocked per bucket by default as in AWS, allowed with `PutBucketEncryption` or in the console
- Server access logging — async delivery to target bucket in AWS S3 access log format (`GetBucketLogging`/`PutBucketLogging`)
- `PublicAccessBlock` — the four flags enforced as in AWS: public ACLs and public bucket policies refused when set or voided for requests without credentials
- Object Ownership — `BucketOwnerEnforced`, the default of a new bucket, turns its ACLs off as in AWS; `ObjectWriter` and `BucketOwnerPreferred` keep them
- `RestoreObject` — `POST ?restore`; accepts `<RestoreRequest>` XML; returns `x-amz-restore` header on HEAD/GET; tools with Glacier lifecycle rules (Veeam, NetBackup) work without errors
- `SelectObjectContent` — `POST ?select`; run SQL queries (SELECT, WHERE, GROUP BY, ORDER BY, aggregates) on CSV and JSON Lines objects, uncompressed or compressed with GZIP or BZIP2, and on Parquet objects; streams results using the Amazon Event Stream binary protocol
- `GetObjectAttributes` — lightweight object metadata (ETag, size, storage class, checksum, parts) without downloading the object body
- Conditional writes — `PutObject` and `CompleteMultipartUpload` with `If-None-Match: *` (atomic create-if-absent) or `If-Match`; conditional deletes with `If-Match`
- Object search & filters — content-type, size range, date range, tags
- AWS IAM and STS protocols on the S3 endpoint — `aws iam` and `aws sts` work with `--endpoint-url`
- Works with `aws s3`, `aws s3api`, the `mc` client, and the S3 SDKs
- Hadoop and Spark through S3A — checked with the hadoop-aws integration and scale tests of Hadoop 3.4.3, and with Spark 3.5 (AWS SDK v1) and 4.1 (AWS SDK v2) writing and reading Parquet through the file and magic committers on a cluster

</details>

<details>
<summary><strong>Web Console</strong></summary>

- **Bucket browser** — AWS S3-style interface with breadcrumb navigation, folder tree, and drag-and-drop upload
- **Object detail view** — full metadata page per object with three tabs: Properties (S3 URI, ARN, ETag, size, content type, custom metadata), Permissions (ACL owner and grants), and Versions (version history with delete markers)
- **Actions toolbar** — context-aware dropdown matching AWS S3 conventions: Copy S3 URI, Copy Object URL, Download, Download folder as ZIP, Calculate folder size, Share public link, Generate presigned URL, View versions, Legal Hold toggle, Rename, Edit tags, Delete
- **Version browser** — "Show Versions" toggle replaces the object list with a flat view of every version and delete marker; supports one-click restore (re-promotes an old version or removes a delete marker), and permanent deletion of specific versions
- **Upload files and folders** — multi-file upload with live progress per file, folder upload preserving directory structure
- **Object rename and tag editing** — rename objects and manage key/value tag sets directly from the console
- **Sessions that last while you work** — activity in any tab keeps the session open, and so does an upload in progress; without activity it ends in every tab
- **Object search & filters** — filter by content-type, size range, date range, and tags
- Responsive layout — works on 1080p through 4K displays
- **Multilingual UI** — English, Spanish, French, German, Italian, Brazilian Portuguese, Simplified Chinese, Japanese, Russian; language packs loaded on demand, zero impact on initial bundle size

</details>

<details>
<summary><strong>Multi-tenancy</strong></summary>

- Full tenant isolation — each tenant has its own users, access keys, buckets, and quotas
- Storage quotas per tenant, and per bucket by size and object count (exposed to Veeam through SOSAPI capacity)
- Concurrent writes reserve quota room, so two uploads cannot both pass against the same free space; deletes and overwrites that do not grow an object are allowed over the quota
- Per-tenant bandwidth throttling
- Global admin cross-tenant visibility without impersonation
- Identity providers of its own for each tenant
- Tenant-scoped bucket permissions with user, group, and tenant-level grants
- User groups — create groups, add members, grant bucket access to an entire group at once
- Cascading deletes with validation

</details>

<details>
<summary><strong>Identity & Access</strong></summary>

- IAM is the authorization model — roles, bucket permissions and attached policies are all IAM policies, evaluated AWS-style (default deny, explicit `Deny` wins)
- Managed policies with versions, inline policies, roles with trust policies and `AssumeRole`; permissions picked from a catalogue in the console
- STS temporary credentials — `GetSessionToken`, `AssumeRole`, session policies, LDAP and OIDC federation
- Local users with roles (global admin, tenant admin, user)
- User groups with scoped membership (global or tenant) and bucket permission grants
- LDAP/AD integration — bind, search filter, group-to-role mappings
- OAuth2/OIDC — Google and Microsoft presets, auto-provisioning via group mappings
- Two-Factor Authentication (TOTP) with QR code enrollment
- JWT sessions with refresh tokens — survive server restarts, shared across cluster nodes
- S3 Signature V4 and V2 for API access
- Access key management — several keys per user, deactivated and activated again, with when each was last used
- Rate limiting, account lockout, password policies

</details>

<details>
<summary><strong>Security</strong></summary>

- Always-on envelope encryption at rest — AES-256-GCM in 64 KB chunks with tamper detection, a per-object DEK wrapped by a database KEK
- KEK rotation without re-encrypting data; encrypted recovery bundle for disaster recovery
- Multiple internal security audits — all identified vulnerabilities fixed
- SSRF protection on webhooks and replication endpoints
- Console session out of reach of scripts — access token in memory only, refresh token in an `HttpOnly`, `SameSite=Strict` cookie
- OAuth2 CSRF state validation
- CORS allowlist (no wildcard)
- Replication credentials encrypted at rest
- Cluster inter-node TLS with auto-generated CA; a node joins with a one-time join code that seals the join package
- Inter-node requests signed with HMAC and refused on replay or tampering
- Audit logging — 70+ event types: sign-ins, users, permissions, bucket settings, identity providers, cluster; external syslog forwarding
- Object Lock enforcement in the console UI — locked objects cannot be deleted or bulk-deleted
- Every nightly scans the dependencies (govulncheck, npm audit) and the code (gosec)
- ISO/IEC 27001, 27017, 27018 and ISO 9001 — MaxIOFS is not certified; [the security reference](https://docs.maxiofs.com/reference/security/#standards-isoiec-27001-27017-27018-and-iso-9001) lists what it provides to an operator's certification

</details>

<details>
<summary><strong>Cluster & High Availability</strong></summary>

- Multi-node cluster — up to 10 nodes tested
- **Dedicated cluster port 8082** — inter-node coordination fully separated from S3 (8080) and Console (8081)
- Automatic failover and health monitoring
- Synchronous replication: a factor of 2 is a mirror (RAID 1) that keeps writing with one node down; a factor of 3 needs one of its two peers
- **Parity** (Reed-Solomon erasure coding across nodes, like RAID 5, and RAID 6 from five nodes): each object is cut in data and parity shards, one per node; it survives 1 node down up to 4 nodes and 2 from 5, and 3 nodes of 1 TB hold 2 TB
- **Storage classes**: a storage class (`GLACIER`, `DEEP_ARCHIVE`…) is kept on nodes of its own, with its own copies or parity; lifecycle transitions move objects to it, and every node still reads them
- A node that comes back is caught up at once with the writes and deletes it missed
- Ciphertext replication with a cluster-shared KEK; retention and legal hold travel with the object
- Anti-entropy, dead-node redistribution, storage-pressure health state
- Elected coordinator for configuration changes; a surviving node takes over when it fails
- HMAC-authenticated inter-node replication
- Every node holds every bucket; each object's copies go to the nodes with the most free space. A factor of 1 keeps one copy (like RAID 0: a node down makes its objects unreadable until it is back)
- Every node holds the users, groups, tenants, access keys, permissions, IAM policies and roles, identity providers, sessions and settings
- Tombstone-based deletion sync — prevents entity resurrection in bidirectional sync
- JWT secret cluster sync — sessions valid across all nodes
- A bucket is listed once, whichever node answers

</details>

<details>
<summary><strong>Operations</strong></summary>

- Prometheus metrics endpoint (`/metrics`)
- Pre-built Grafana dashboard: S3 operations and errors, storage, objects, sign-ins, Object Lock, background tasks, latency and throughput, per node and bucket
- Background object integrity scrubber — MD5 recomputed from disk vs stored ETag, 24h cycle
- Maintenance mode — toggle read-only via web console, no restart required
- Disk space and tenant quota alerts — SSE notifications + SMTP email on threshold escalation
- External syslog targets — TCP/UDP/TLS, RFC 5424 structured data
- Log level configurable at runtime
- Crash-safe metadata — object commits are fsynced before returning, with one WAL sync shared by concurrent writers; other writes use a per-second WAL sync; an unclean shutdown triggers a non-destructive reconcile
- Interrupted writes are undone or confirmed at the next start, before the server serves traffic
- Offline tools — `maxiofs recover` rebuilds the metadata store from the object files, `maxiofs reconcile` indexes objects on disk that the index lacks, `maxiofs repair-pointers` rebuilds latest-object pointers from versions, `maxiofs migrate-layout` moves objects to the current on-disk layout

</details>

---

## Quick Start

### Docker — one command

```bash
docker run -d \
  --name maxiofs \
  -p 8080:8080 \
  -p 8081:8081 \
  -v maxiofs-data:/data \
  -e MAXIOFS_BOOTSTRAP_ACCESS_KEY=maxiofsadmin \
  -e MAXIOFS_BOOTSTRAP_SECRET_KEY=pick-your-own-secret \
  maxiofs/maxiofs:latest
```

- **Web Console:** http://localhost:8081 — login: `admin` / `admin`
- **S3 API:** http://localhost:8080 — with the key pair above, ready to use

The two `BOOTSTRAP` variables hand the administrator that S3 key pair when the
deployment has none, so a client connects without a trip through the console
first. They apply once: a deployment that already has a key ignores them.

> ⚠️ Change the default password immediately after first login.

> **Cluster deployments**: also expose `-p 8082:8082` and restrict port 8082 to cluster node IPs only. See [Cluster](https://docs.maxiofs.com/deployment/cluster/).

### Docker Compose

```bash
git clone https://github.com/MaxioFS/MaxioFS.git
cd MaxioFS
make docker-up          # Single node
make docker-monitoring  # + Prometheus & Grafana
```

### Binary

```bash
# Linux x86-64; the other platforms are in the releases page
curl -L https://github.com/MaxIOFS/MaxIOFS/releases/download/v1.13.0/maxiofs-linux-amd64-v1.13.0 -o maxiofs
chmod +x maxiofs
./maxiofs --data-dir ./data
```

### Test with AWS CLI

First create an S3 access key in the Web Console:

1. Open http://localhost:8081 and log in with `admin` / `admin`
2. Go to the user/access keys section
3. Create a new access key and secret key for S3 clients

```bash
aws configure --profile maxiofs
# AWS Access Key ID: <your-created-access-key>
# AWS Secret Access Key: <your-created-secret-key>
# Default region: us-east-1

aws --profile maxiofs --endpoint-url http://localhost:8080 s3 mb s3://my-bucket
aws --profile maxiofs --endpoint-url http://localhost:8080 s3 cp file.txt s3://my-bucket/
aws --profile maxiofs --endpoint-url http://localhost:8080 s3 ls s3://my-bucket/
```

### Install as a system service

**Debian / Ubuntu**
```bash
sudo dpkg -i maxiofs_v1.13.0_amd64.deb
sudo systemctl enable --now maxiofs
```

**RHEL / Rocky / Alma / Fedora**
```bash
sudo rpm -i maxiofs-1.13.0-1.x86_64.rpm
sudo systemctl enable --now maxiofs
```

---

## Build from Source

Go 1.27.5+ and Node.js 24+ required to build (an older Go downloads 1.27.5 itself). The resulting binary has no runtime dependencies.

```bash
git clone https://github.com/MaxioFS/MaxioFS.git
cd MaxioFS
make build        # Build for current platform
make build-all    # Cross-compile for Linux, macOS, Windows
make deb          # Build Debian package (Linux only)
make rpm          # Build RPM package (Linux only)
```

---

## Documentation

The full help, with screenshots of every console page, is at
**[docs.maxiofs.com](https://docs.maxiofs.com/)**: installation, deployment,
the console, S3 tools, the CLI, integrations, operations and reference. The
test suite and its benchmarks are in [TESTING.md](TESTING.md).

---

## Performance

One node on a virtual machine: 16 vCPU (Xeon E5-2699 v4), 62 GB RAM, SSD by Fibre Channel, encryption at rest on. Reads measured with `warp`, writes with Object Lock as Veeam writes them. No errors.

| Load | Clients | Rate | p50 | p99 |
|------|---------|------|-----|-----|
| GET 4 KiB | 128 | 10,789 req/s | 5.9 ms | 70 ms |
| HEAD | 128 | 17,302 req/s | 5.5 ms | 40 ms |
| GET 1 MiB | 64 | 1,257 MiB/s | 47 ms | 130 ms |
| GET 16 MiB | 32 | 1,494 MiB/s | 335 ms | 449 ms |
| PUT 64 KB, Object Lock | 64 | 667 req/s | 54 ms | 365 ms |
| PUT 4 MB, Object Lock | 64 | 594 MB/s | 362 ms | 724 ms |

Reads are bound by CPU, not the disk: a physical server or faster cores raise them. Details in [Performance](https://docs.maxiofs.com/internals/performance/).

---

## Testing

```bash
go test ./...                          # 5,400+ backend tests (630+ files)
cd web/frontend && npm run test        # 188 frontend tests
```

---

## Known Limitations

- **No erasure coding within one node** — parity is across nodes; a single node's redundancy relies on filesystem/RAID
- **No transition to an external cloud** — lifecycle transitions move objects to storage classes kept on nodes of the cluster
- **No per-tenant encryption keys** — envelope encryption uses one server KEK (rotatable, per-object DEKs); external KMS/HSM integration is planned; SSE-C keys are the client's
- **Quotas are enforced per node** — writes in flight on different cluster nodes do not see each other, so usage can pass a quota by what was in flight at the same time
- **Cluster tested up to 10 nodes**
- **No SAML** — use OAuth2/OIDC instead
- **No SOC 2 / ISO 27001 certification** — comprehensive internal audit completed

---

## Release History

**v1.13.0** *(stable, 2026-12-28)*: bucket permissions with a date expire;
changes made in a cluster are no longer undone by another node; the console's
session is out of reach of scripts; access keys can be deactivated; bucket
policies, lifecycle and multipart uploads closer to AWS. Read the changelog's
*Before upgrading*: a lifecycle rule whose date has passed goes on deleting.

Every release, and what to do before upgrading, is in the
[changelog](CHANGELOG.md).

---

## Contributing

Pull requests are welcome: [CONTRIBUTING.md](CONTRIBUTING.md) says how to build, test and send one. For significant changes, open an issue first. Everyone taking part follows the [code of conduct](CODE_OF_CONDUCT.md).

---

## Security

Found a vulnerability? [Report it privately](https://github.com/MaxIOFS/MaxIOFS/security/advisories/new), never in a public issue: [SECURITY.md](SECURITY.md) says how.

Default credentials are `admin`/`admin` — **change them immediately in any non-test deployment.**

---

## Support

MaxIOFS is MIT licensed and every feature is included. Community support is free, in [Discussions](https://github.com/MaxioFS/MaxioFS/discussions) and [Issues](https://github.com/MaxioFS/MaxioFS/issues).

Paid services, from its author:

- **Support contract** — priority answers, with response times agreed in writing
- **Migration** — from MinIO, AWS S3 or other S3 storage
- **Deployment** — sizing, clusters, Veeam, single sign-on

Write to [support@maxiofs.com](mailto:support@maxiofs.com).

---

## License

[MIT](LICENSE) © 2024–2026 Aluisco Ricardo / MaxIOFS

---

<div align="center">

**[maxiofs.com](https://maxiofs.com)** · [Issues](https://github.com/MaxioFS/MaxioFS/issues) · [Discussions](https://github.com/MaxioFS/MaxioFS/discussions)

</div>
