# MaxIOFS RPM Specification
# This spec file is used to build RPM packages for RHEL/CentOS/Fedora/Rocky/Alma Linux
#
# Build with: make rpm (recommended)
# Or manually: rpmbuild --define "version X.Y.Z" -ba maxiofs.spec
#
# Note: Version is injected by Makefile via --define "version $(VERSION_CLEAN)"
# Do NOT hardcode version here - it will be overridden during build

%define name maxiofs
%{!?version: %define version 1.13.0}
%{!?release: %define release 1}
%define debug_package %{nil}

Name:           %{name}
Version:        %{version}
Release:        %{release}
Summary:        High-Performance S3-Compatible Object Storage
License:        MIT
URL:            https://github.com/maxiofs/maxiofs
Source0:        %{name}-%{version}.tar.gz

BuildRequires:  systemd-rpm-macros

Requires:       glibc
Requires:       logrotate
Requires(pre):  shadow-utils
Requires(post): systemd
Requires(preun): systemd
Requires(postun): systemd

Recommends:     nginx
Suggests:       certbot

%description
MaxIOFS is a high-performance, S3-compatible object storage system
built in Go with an embedded React web interface.

Features:
* S3 API with AWS Signature V2 and V4, multipart uploads and presigned URLs
* Always-on encryption at rest (AES-256-GCM envelope encryption) and SSE-C
* Cluster: replication factor or Reed-Solomon parity across nodes
* Storage classes on groups of nodes; lifecycle transitions and expiration
* IAM and STS (AWS protocols), bucket policies, ACLs and Block Public Access
* Multi-tenancy with isolation, quotas and bandwidth caps
* Object Lock (WORM) and versioning
* LDAP and OpenID Connect sign-in; two-factor authentication (TOTP)
* Audit log, Prometheus metrics and Grafana dashboard
* Bucket replication to other S3 endpoints
* Inter-node TLS with an auto-generated CA and automatic certificate renewal
* Web-based management console in a single binary

%prep
%setup -q

%build
# Binary already compiled by Makefile - nothing to do here

%install
# Create directory structure
mkdir -p %{buildroot}/opt/maxiofs
mkdir -p %{buildroot}/etc/maxiofs
mkdir -p %{buildroot}/etc/logrotate.d
mkdir -p %{buildroot}%{_unitdir}
mkdir -p %{buildroot}/var/lib/maxiofs
mkdir -p %{buildroot}/var/log/maxiofs
mkdir -p %{buildroot}%{_docdir}/%{name}

# Install binary
install -m 0755 build/maxiofs %{buildroot}/opt/maxiofs/maxiofs

# Install config example ONLY (actual config created in %post)
install -m 0644 config.example.yaml %{buildroot}/etc/maxiofs/config.example.yaml

# Install systemd service
install -m 0644 rpm/maxiofs.service %{buildroot}%{_unitdir}/maxiofs.service

# Install logrotate config
install -m 0644 rpm/maxiofs.logrotate %{buildroot}/etc/logrotate.d/maxiofs

# Install documentation
install -m 0644 README.md %{buildroot}%{_docdir}/%{name}/
install -m 0644 CHANGELOG.md %{buildroot}%{_docdir}/%{name}/
install -m 0644 TODO.md %{buildroot}%{_docdir}/%{name}/
install -m 0644 LICENSE %{buildroot}%{_docdir}/%{name}/ || true
install -m 0644 TESTING.md %{buildroot}%{_docdir}/%{name}/
# The guides by their earlier names; the full help is the documentation site.
install -m 0644 docs/deployment/single-node.md %{buildroot}%{_docdir}/%{name}/DEPLOYMENT.md
install -m 0644 docs/deployment/docker.md %{buildroot}%{_docdir}/%{name}/DOCKER.md
install -m 0644 docs/deployment/cluster.md %{buildroot}%{_docdir}/%{name}/CLUSTER.md
install -m 0644 docs/operations/index.md %{buildroot}%{_docdir}/%{name}/OPERATIONS.md
install -m 0644 docs/reference/configuration.md %{buildroot}%{_docdir}/%{name}/CONFIGURATION.md
install -m 0644 docs/reference/api.md %{buildroot}%{_docdir}/%{name}/API.md
install -m 0644 docs/reference/security.md %{buildroot}%{_docdir}/%{name}/SECURITY.md
install -m 0644 docs/reference/sso.md %{buildroot}%{_docdir}/%{name}/SSO.md
install -m 0644 docs/internals/architecture.md %{buildroot}%{_docdir}/%{name}/ARCHITECTURE.md
install -m 0644 docs/internals/performance.md %{buildroot}%{_docdir}/%{name}/PERFORMANCE.md

%pre
# Create maxiofs system user if it doesn't exist
if ! getent passwd maxiofs >/dev/null 2>&1; then
    echo "Creating maxiofs system user..."
    useradd --system --no-create-home --user-group \
            --home-dir /var/lib/maxiofs \
            --comment "MaxIOFS Server" \
            --shell /sbin/nologin maxiofs
fi

# CRITICAL: Backup existing config.yaml before rpm unpacks new files
# This protects service credentials (replication, IDP, share links) during upgrades
if [ -f /etc/maxiofs/config.yaml ]; then
    echo "Backing up existing config.yaml (contains service credentials and secrets)..."
    cp -p /etc/maxiofs/config.yaml /etc/maxiofs/config.yaml.rpm-backup
    echo "Backup created at /etc/maxiofs/config.yaml.rpm-backup"
fi

%post
# On upgrade: restart the service if it was running before the package was replaced.
# %systemd_postun_with_restart runs too late (old %postun); doing it here ensures
# the new binary is picked up immediately after installation.
if [ $1 -gt 1 ]; then
    /bin/systemctl try-restart maxiofs.service >/dev/null 2>&1 || :
fi

# A new installation gives its directories to the service user. On an
# upgrade they are already its own: the service writes as that user.
if [ $1 -eq 1 ]; then
    chown maxiofs:maxiofs /var/lib/maxiofs /var/log/maxiofs
fi

# CRITICAL: Restore config.yaml from backup if it was deleted during upgrade
if [ ! -f /etc/maxiofs/config.yaml ] && [ -f /etc/maxiofs/config.yaml.rpm-backup ]; then
    echo "Restoring config.yaml from backup (preserving service credentials)..."
    cp -p /etc/maxiofs/config.yaml.rpm-backup /etc/maxiofs/config.yaml
    rm -f /etc/maxiofs/config.yaml.rpm-backup
    echo "✅ Configuration restored successfully!"
elif [ ! -f /etc/maxiofs/config.yaml ]; then
    # Fresh install - create from example
    echo "Creating initial config.yaml from example..."
    cp /etc/maxiofs/config.example.yaml /etc/maxiofs/config.yaml
    # Adjust data_dir for system installation
    sed -i 's|data_dir: "./data"|data_dir: "/var/lib/maxiofs"|' /etc/maxiofs/config.yaml
else
    # Config exists and no backup needed
    echo "Preserving existing config.yaml (contains service credentials and secrets)"
    # Clean up backup if it exists
    rm -f /etc/maxiofs/config.yaml.rpm-backup
fi

# Set ownership and permissions for config files
if [ -f /etc/maxiofs/config.yaml ]; then
    chown maxiofs:maxiofs /etc/maxiofs/config.yaml
    chmod 0640 /etc/maxiofs/config.yaml
fi

if [ -f /etc/maxiofs/config.example.yaml ]; then
    chown maxiofs:maxiofs /etc/maxiofs/config.example.yaml
    chmod 0644 /etc/maxiofs/config.example.yaml
fi

# Set permissions
chmod 0750 /var/lib/maxiofs
chmod 0750 /var/log/maxiofs

# Reload systemd
%systemd_post maxiofs.service

# Check if this is a new installation or an upgrade
if [ $1 -eq 1 ]; then
    # New installation
    echo "MaxIOFS installed. Review /etc/maxiofs/config.yaml before starting."
    echo "Setup guide: %{_docdir}/%{name}/DEPLOYMENT.md"
    echo "After first start, download the encryption recovery bundle (see docs)."
else
    # Upgrade
    echo "MaxIOFS upgraded. Your config.yaml was preserved."
    echo "Changes: %{_docdir}/%{name}/CHANGELOG.md"
fi

%preun
%systemd_preun maxiofs.service

%postun
%systemd_postun_with_restart maxiofs.service

if [ $1 -eq 0 ]; then
    # Complete removal (not upgrade)
    echo "MaxIOFS removed. Your config, data directory and logs were kept."
    echo "Removing them is permanent."
fi

%files
%defattr(-,root,root,-)
/opt/maxiofs/maxiofs
%{_unitdir}/maxiofs.service
/etc/logrotate.d/maxiofs
%config(noreplace) /etc/maxiofs/config.example.yaml
%attr(0750,maxiofs,maxiofs) %dir /var/lib/maxiofs
%attr(0750,maxiofs,maxiofs) %dir /var/log/maxiofs
%{_docdir}/%{name}/

%changelog
* Mon Dec 28 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.13.0-1
- Release v1.13.0 — S3 closer to AWS, changes that stay in a cluster, a console
  session its scripts cannot read, security fixes
- Before upgrading: check the lifecycle rules whose date has passed, which go on
  deleting; a bucket created through the S3 API blocks public access; expired
  bucket permissions are removed
- An access key can be deactivated and activated again
- Bucket policies take more condition keys and wildcard resources
- Realtime replication and notifications cover every write and delete

* Fri Dec 11 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.12.0-1
- Release v1.12.0 — S3 closer to AWS, a faster S3 request, a fuller audit log,
  security fixes
- Before upgrading: set the tenant of each Microsoft identity provider; add a
  bucket policy rule where a public-read bucket ACL opened its objects; check
  the webhooks set in the console, which are sent from now on
- Presigned URLs work for any request; an S3 request takes half the CPU
- Object Ownership as in AWS: a bucket created after upgrading has its ACLs off
- Bucket, IAM, identity provider and cluster changes are audited
- Built with Go 1.27.5

* Sun Nov 22 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.11.0-1
- Release v1.11.0 — S3 Select over Parquet, permissions held to what each user
  holds, security fixes
- Before upgrading: a bucket owner no longer holds s3:* on its bucket, only what
  its own permissions allow. Grant them first (a Veeam account, for one)
- S3 Select reads Parquet and objects compressed with GZIP or BZIP2; only a
  SELECT runs
- A tenant administrator grants only what it holds; an inactive tenant stops as
  a whole; parts of uploads in progress count against the quotas
- Built with Go 1.27.4 (GO-2026-6859)

* Wed Nov 11 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.10.0-1
- Release v1.10.0 — disk-full handling, recovery, cluster sync
- Writes stop at 99.5% of the disk with 507 InsufficientStorage; reads, deletes
  and retention keep working
- maxiofs recover gives back each bucket's settings and Object Lock, shows its
  progress and takes --storage-root
- A node joining a cluster takes everything the cluster replicates; settings and
  logging targets are the same on every node
- Auto Sync reads Google Workspace and Microsoft tenants; S3 writes about 5 times
  faster under load; uploads encrypted as they arrive
- /metrics takes a bearer token (metrics.token); trust_private_networks is off by
  default
- The console checks each bucket's permissions on every read

* Thu Nov 05 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.9.0-1
- Release v1.9.0 — parity, storage classes, SSE-C, identity providers that follow
  the directory, security hardening
- Reed-Solomon parity across nodes as an alternative to the replication factor,
  from three nodes
- Storage classes kept on groups of nodes, each with its own copies or parity;
  lifecycle transitions move objects to them; lifecycle rules filter by tags and size
- SSE-C: keys sent by the client over HTTPS, blocked per bucket until allowed, as
  in AWS
- A session follows its identity provider; OpenID Connect back-channel logout;
  Auto Sync reads LDAP directories and Keycloak realms every hour; an email
  belongs to one user
- A node joins a cluster with a one-time join code that seals the cluster's keys;
  a sign-out ends the session on every node
- The digests and signed chunks of a write are checked; a COMPLIANCE retention
  cannot be turned into GOVERNANCE; multipart parts in progress are encrypted;
  X-Forwarded-For is read from the right
- Built with Go 1.27.3; the console's Content-Security-Policy runs no inline script
  but its own; new data directories are created 0750
- S3 errors, ETags and null versions as in AWS; Hadoop and Spark through S3A
  verified; signed PUTs about 10 times faster

* Tue Oct 13 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.8.0-1
- Release v1.8.0 — cluster data placement, bucket policies and Block Public Access
  as in AWS, sign-in security, monitoring
- Every node holds every bucket; a replication factor of 1 keeps one copy of each
  object; draining a node moves its objects before it leaves service
- Bucket policies are evaluated again with the caller's IAM policies; Block Public
  Access applies as in AWS; the console edits policies as rules
- A two-factor sign-in needs the password step; any node serves a sign-in
- An OAuth sign-in asks for the two-factor code; its code, identity provider
  changes and an administrator's unlock work on every node of a cluster
- Every metric reaches Prometheus, by S3 operation instead of path; the Grafana
  dashboard shows S3, storage, sign-ins, Object Lock and background tasks per
  node and bucket; new alert rules
- The secret for stored credentials lives in the database, shared by the cluster
- Copies between nodes keep every version, Object Lock and metadata changes
- Quotas refuse growth but never deletes; tenant storage follows smaller
  overwrites; the bandwidth cap paces form uploads

* Fri Sep 18 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.7.0-1
- Release v1.7.0 — new on-disk storage layout, interrupted-write recovery, security pass
- Storage layout v2: an object is one file named by a digest of its key, with no
  directories built from key components. Two keys differing only in case, a key and its
  own name followed by a slash, and a key ending in .metadata are all distinct now. An
  existing installation is migrated on first start; `maxiofs migrate-layout --dry-run`
  runs it by hand
- A write interrupted between storing its bytes and committing the index entry is undone
  or confirmed at the next start, before the server serves traffic: a killed overwrite,
  multipart completion or part replacement no longer leaves an object whose size and
  ETag disagree with what a GET delivers. Object, version and multipart-part commits
  fsync before returning, and the bucket mutation lock is released before waiting on
  that fsync so concurrent writers share Pebble's group commit
- [SECURITY] A session policy is now consulted for every resource an operation touches,
  not only the one named in the URL — closes a path where a denied GetObject was still
  reachable through CopyObject
- [SECURITY] Twenty-one console mutation routes and five IAM role/policy routes
  resolved the wrong tenant; a global administrator could change another tenant's
  bucket, and one tenant could read or delete another's IAM roles
- [SECURITY] /debug/pprof/* answered any authenticated request instead of a global
  administrator only, because the routes hung off the root router outside the
  subrouter that authenticates
- The S3 rate limit answers SlowDown in an XML error document instead of a bare 429;
  the console keeps its own limit unchanged
- `maxiofs reconcile` restores metadata entries missing from the index and repairs
  entries left describing bytes an overwrite already replaced, reading identity from
  the object's sidecar
- `maxiofs repair-pointers --drop-orphans` removes version entries that name no bucket,
  which were previously reported as failures

* Wed Aug 26 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.6.0-1
- Release v1.6.0 — IAM is the authorization model, AWS IAM/STS protocols, security pass
- IAM: roles, bucket permissions and attached policies are all IAM policies, evaluated
  AWS-style (default deny, explicit Deny wins). Permissions are picked from a catalogue
  and granted per bucket; nobody edits a policy document. Existing permissions are
  converted once, on the boot that upgrades the installation (migrations 18 and 19)
- STS: short-lived ASIA credentials that project an existing user, with optional session
  policies that can only narrow access, and federation so headless clients trade LDAP or
  OAuth credentials for S3 credentials instead of holding permanent keys
- The AWS STS and IAM protocols answer on POST / of the S3 endpoint, so `aws sts` and
  `aws iam --endpoint-url` work unmodified
- [SECURITY] Forwarded inter-node requests could be forged or replayed: the signature
  covered neither the caller's identity nor the request. It now covers the method, the
  full URI, the body digest, the identity and a recorded nonce
- [SECURITY] Five endpoints performed no authorization beyond requiring a session; the
  tenant boundary is enforced in both directions; an ACL can no longer overrule an
  explicit policy denial; a tenant administrator can no longer take over the global
  administrator account
- Shutdown no longer risks a Pebble panic: every component is stopped and waited for
  before the metadata store closes
- A bucket that ever held a key containing a slash can be deleted over S3 again
- Alerts that fired before the console connected are no longer lost, repeated alerts for
  one condition no longer crowd out the rest, and successful deletions are no longer
  styled as failures in the audit log
- Dependencies: Pebble v2 2.1.7, logrus 1.10.2, testify 1.12.1, modernc sqlite 1.57.0
  and the AWS SDK

* Sat Jul 18 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.5.2-1
- Release v1.5.2 — Urgent listing-pagination fix + Pebble hard-kill durability
- NOTE: v1.5.1 was withdrawn shortly after publication and is not available. Its
  unclean-shutdown reconciliation could remove latest-object index entries for versioned
  objects after a crash (object data and per-version metadata, including Object Lock
  retention, were unaffected). If installed, upgrade and run `maxiofs repair-pointers
  --dry-run` with the server stopped
- [CRITICAL FIX] Listing pagination silently lost one object per page of 1,000 (present since
  the Pebble migration): NextMarker pointed at the first key of the NEXT page while marker
  consumption resumes strictly after the marker. Backup verify/repair tools (Veeam, Duplicati)
  saw existing files as missing. Fixed in all paginated paths with round-trip regression tests
- [FEATURE] Pebble durability on hard kill: per-second WAL fsync bounds metadata loss to ~1s;
  destructive operations (deletes, multipart complete) fsync immediately; unclean shutdowns
  are detected via a CLEAN_SHUTDOWN sentinel and the metadata store is re-indexed against the
  on-disk object tree in the background (lost entries restored from sidecars). Reconciliation
  is non-destructive: no automatic process removes metadata because a data path is absent
- [FEATURE] New `maxiofs repair-pointers` offline tool: rebuilds missing latest-object index
  entries from surviving per-version metadata, preserving Object Lock retention and legal hold
- [CHANGE] Dead-code sweep across backend and frontend (verified: zero production callers)

* Fri Jul 10 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.5.0-1
- Release v1.5.0 — Always-on envelope encryption, disaster recovery, ciphertext HA replication,
  per-tenant bandwidth limits, per-bucket quotas, and major data-safety fixes
- [FEATURE] Envelope encryption always on: per-object DEK wrapped by a database-stored KEK;
  multi-format reader keeps plaintext/legacy objects readable
- [FEATURE] Encryption recovery bundle (passphrase-encrypted key export) + console banner
- [FEATURE] KEK rotation via background worker (re-wraps DEKs, never re-encrypts data)
- [FEATURE] maxiofs recover: rebuilds the metadata store from the on-disk object tree
- [FEATURE] Ciphertext HA replication with a cluster-shared KEK (no decrypt/re-encrypt per hop)
- [FEATURE] Per-tenant bandwidth throttling and per-bucket storage quotas (Veeam SOSAPI)
- [FIX] Quota-rejected overwrites no longer destroy the existing object
- [FIX] Crash-safe overwrites via staged-sidecar two-phase commit with self-healing repair
- [FIX] HA replication 404 (unregistered route prefix) fixed across all 13 sender URLs
- [FIX] Replicas/recovery preserve LastModified (anti-entropy multipart churn eliminated)
- [FIX] Metadata save failures now fail the S3 write instead of a silent 200
- [FIX] Windows: transient AV/indexer locks no longer orphan deleted objects
- [CHANGE] Encryption opt-out removed from bucket creation; docker-cluster targets removed

* Tue Jun 30 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.4.2-1
- Release v1.4.2 — Bug fixes, security hardening, and dependency updates
- [SECURITY] Constant-time S3 secret-key comparison (removes timing side-channel)
- [SECURITY] Account-status enumeration fixed (status checked before bcrypt)
- [SECURITY] RBAC stub logs a startup warning and records every denial for audit
- [SECURITY] S3 access secret keys encrypted at rest (AES-256-GCM); plaintext keys still readable
- [SECURITY] Inter-node proxy strips spoofable X-MaxIOFS-* headers from external requests
- [SECURITY] Key derivation upgraded to PBKDF2-SHA256 (>= 310000 iterations)
- [SECURITY] Legacy SHA-256 password hashing retired for new passwords (bcrypt only)
- [SECURITY] Tenant-scoped admins no longer receive cross-tenant SSE notifications
- [SECURITY] Mutating Console API requests capped at 1 MiB where uploads are not expected
- [SECURITY] unsafe-eval removed from console CSP; HSTS now sent on the console endpoint
- [SECURITY] Object storage directories created with 0750 (no longer world-readable)
- [SECURITY] Refresh tokens rejected for deactivated/suspended accounts
- [FIX] Web console: bucket inventory can now be turned off once enabled (always-visible Save button; Save enabled only with pending changes; destination not required when disabling)
- [FIX] Collapsed sidebar no longer hides Users submenu entries (shown as top-level icons)
- [FIX] PutObject tenant-quota TOCTOU eliminated with an atomic SQL compare-and-swap
- [FIX] Versioning metrics race fixed with a per-key shard mutex
- [FIX] deleteSpecificVersion re-queries versions after delete (no stale snapshot)
- [FIX] HA fanout replication pinned to the exact locally-written version
- [FIX] Login rate-limiter TOCTOU fixed with an atomic check-and-record
- [FIX] Rate-limiter cleanup goroutines no longer leak (stoppable, stopped on reconfigure)
- [FIX] Inter-node proxy streams request bodies instead of buffering them in RAM (up to 10 GB)
- [FIX] SearchObjects scan limit capped to avoid large-bucket OOM
- [FIX] UpdateObjectMetadata no longer returns 404 in versioning-enabled buckets
- [FIX] validateObjectName rejects ".." path segments anywhere in the key (path-traversal)
- [FIX] Bucket permissions scoped by bucket tenant; same-named buckets no longer collide
- [FIX] Global admins can manage object ACL/legal-hold on tenant buckets via tenantId
- [FIX] Global-admin checks no longer depend on role ordering
- [FIX] GET /api/v1/users returns the real username instead of the internal user ID
- [FIX] Frontend consistently unwraps wrapped { success, data } Console API responses
- [FIX] share generateID propagates crypto/rand errors instead of returning an all-zero ID
- [CHANGE] Dependency updates — Go minor/patch and frontend npm within semver ranges; no majors

* Mon May 18 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.4.1-1
- Release v1.4.1 — Security fixes, multilingual UI (9 languages), event-driven cluster sync, BadgerDB removal, stability fixes
- [SECURITY] OAuth callback tokens moved from redirect URL to server-side one-time code exchange (RFC 6819)
- [SECURITY] Deactivated users can no longer use JWT tokens after deactivation (ValidateJWT now checks user.Status)
- [NEW] Multilingual UI — EN/ES/FR/DE/IT/PT/ZH/JA/RU; language chunks loaded on demand, main bundle unchanged
- [NEW] Event-driven cluster config sync — immediate fan-out to all peer nodes on every mutating operation
- [REMOVED] BadgerDB fully removed; Pebble is now the sole metadata engine
- [FIX] Quota not enforced on versioned-bucket uploads
- [FIX] PutObjectTags concurrent update race (per-bucket mutex now applied)
- [FIX] Data race in replication rule scheduler lastSync map
- [FIX] Replication cleanup DB errors now logged at Warn level
- [FIX] HA metadata fanout JSON marshal errors no longer silently ignored
- [FIX] Stop() double-call panic in lifecycle worker and deletion-log sync manager
- [FIX] See CHANGELOG.md for complete list of fixes

* Sun May 03 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.4.0-1
- Version 1.4.0 — Role capabilities system, multipart metadata security fix, Object Lock versionId fixes,
  versioning/metrics consistency, CopyObject tag directives, presigned URL improvements, S3 Select fixes,
  multipart pagination, inventory fixes, lifecycle delete-marker cleanup, console access revocation

* Tue Apr 21 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.3.0-1
- Version 1.3.0 — HA cluster: write quorum, read fallback, anti-entropy scrubber, dead-node redistribution,
  storage-pressure health state, stale-node reconciler, inter-node S3 proxy with HMAC auth
- CLUSTER: Synchronous write quorum (ceil(factor/2)); 503 ErrClusterDegraded on quorum miss with rollback
- CLUSTER: Read fallback across ordered replica list; TryProxyRead with 404/5xx retry and markNodeUnavailable
- CLUSTER: Anti-entropy scrubber — LWW reconciliation, Pebble checkpoint, ha_scrub_runs table, 24h cycle
- CLUSTER: Dead-node redistribution — HealthStatusDead, DeadNodeReconciler, drain endpoint, last-survivor guard
- CLUSTER: Storage-pressure health state — threshold/release hysteresis, excluded from writes, SSE events
- CLUSTER: Stale-node reconciler — ModeOffline/ModePartition, bidirectional tombstone sync, HA object delta sync
- CLUSTER: Inter-node S3 proxy — NewDynamicProxyClient, HMAC auth, loop prevention, buildInternalS3URL
- CLUSTER FIX: Sync tables never created; all inter-node synchronization was permanently disabled
- CLUSTER FIX: Cluster join broken; primary sent console URL instead of cluster port URL to joining nodes
- CLUSTER FIX: TLS verification failed in real multi-node deployments (SANs hardcoded to localhost only)
- CLUSTER FIX: Inter-node sync rejected with TLS errors (clients built before CA was loaded)
- CLUSTER FIX: Access keys unavailable on new nodes for 30 s after join; kickstartNewNodeSync added
- CLUSTER FIX: public_console_url broke inter-node communication and direct node access
- CLUSTER FIX: Remote nodes always showed 0 GB disk capacity (health endpoint wrapped in APIResponse envelope)
- Plus all cluster and session bug fixes from the [Unreleased] changelog

* Thu Apr 02 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.2.0-1
- Version 1.2.0 — Pebble v2, S3 Select, RestoreObject, OwnershipControls, BucketNotifications delivery,
  BucketLogging middleware, BucketInventory S3 API, version browser UI, Docker multi-arch, 30+ bug fixes
- CRITICAL FIX: Metadata store not closed on shutdown — writes since last compaction were silently lost
- METADATA: Upgraded Pebble from v1.1.5 to v2.1.4; automatic on-disk migration from v1 on first start
- METADATA: New option storage.metadata_cache_size_mb (default 256 MB); increase for Veeam B&R workloads
- METADATA: Pre-tuned for write-heavy loads: 64 MB MemTable, bloom filters L1-L6, 2-4 compaction goroutines
- S3 API: SelectObjectContent (POST ?select) — SQL queries on CSV/JSON, Event Stream binary output
- S3 API: RestoreObject (POST ?restore) — Glacier-compatible with x-amz-restore header on HEAD/GET
- S3 API: OwnershipControls (GET/PUT/DELETE ?ownershipControls) — required by AWS SDK v2
- S3 API: BucketNotifications — real async webhook delivery with prefix/suffix/event-type filtering
- S3 API: BucketLogging — access log middleware writing S3-format log objects to target bucket
- S3 API: BucketInventory — full S3 Inventory Configuration API (GET/PUT/DELETE ?inventory)
- UI: Version browser — Show Versions toggle with restore, delete marker removal, specific version delete
- UI: Actions dropdown context-aware (bucket info vs object actions based on selection state)
- UI: Bucket list search moved inline into table header
- UI: Bucket creation encryption toggle defaults to server setting
- FIX: COMPLIANCE Object Lock retention did not prevent bucket deletion by global admins
- FIX: GOVERNANCE bypass flag ignored when deleting a specific object version
- FIX: ListMultipartUploads captured by ListObjects due to gorilla/mux route registration order
- FIX: Panic pebble: closed on graceful shutdown (BucketAccessLogger race with Pebble close)
- FIX: Inventory report ETag was file size in hex instead of MD5 checksum
- FIX: Object deletion order: metadata deleted before physical file
- FIX: isBucketEmpty silently deleted orphaned physical files as side effect
- FIX: Bucket encryption not reflected in dashboard (BucketWithLocation missing Encryption field)
- FIX: Bucket encryption metadata not persisted when global encryption enabled
- FIX: Non-admin users could not delete their own buckets (snake_case vs camelCase mismatch)
- FIX: Regular tenant users had buckets assigned to tenant ownerType instead of user ownerType
- FIX: Non-admin users could not see buckets they created
- FIX: Session sliding window: fixed 15-min expiry replaced with activity-based refresh
- FIX: Idle timer logged out user during active file upload
- FIX: Proactive token refresh silently abandoned on transient failure
- FIX: Stale account-locked notification shown on fresh installations
- FIX: cleanupEmptyDirectories never cleaned (relative vs absolute path comparison bug)
- FIX: Inventory settings always showed as disabled (API envelope double-unwrap)
- FIX: 2FA login HTTP 500 on NULL tenant_id (sql.NullString scan)
- FIX: Vite compiled absolute /assets/ paths; changed to relative base ./
- FIX: RestoreAlreadyInProgress and NoSuchConfiguration returned 500 instead of 409/404
- FIX: Actions dropdown opened off-screen near viewport bottom
- DOCKER: Multi-arch images (amd64+arm64) published to DockerHub on version tags
- CI/CD: GitHub Actions updated to Node.js 24 runtime
- TESTS: Added unit tests for replication, SSRF, object integrity, cleanupEmptyDirectories

* Wed Mar 25 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.1.0-1
- Version 1.1.0 - AWS S3 UI overhaul, S3 compatibility improvements, and security fixes
- UI: Actions toolbar in bucket browser — replaced per-row action buttons with a single AWS S3-style
  Actions dropdown operating on checkbox-selected items; supports Copy S3 URI, Copy URL, Download,
  Download as ZIP, Calculate Folder Size, Share, Presigned URL, View Versions, Legal Hold, Rename,
  Edit Tags, Delete; actions disabled automatically based on selection count/type
- UI: Object detail view — clicking a file opens a full-page detail page with Properties (S3 URI,
  ARN, URL, Key, size, ETag, content type, storage class, metadata — copy buttons on all fields),
  Permissions (ACL owner and grants, lazy-loaded), and Versions (history with delete markers, lazy-loaded)
- UI: Bucket browser breadcrumb — inline breadcrumb (Buckets > bucket > folder) replaces the
  "Back to Buckets" button; page title dynamically shows current folder name
- UI: Object rename via Actions menu — copies data+metadata+tags to new key, deletes original;
  blocked for COMPLIANCE retention or active Legal Hold
- UI: Object tags editor via Actions menu — view and edit S3 object tags inline
- UI: Folder download as ZIP — streams up to 10,000 objects / 10 GB without server buffering
- UI: Folder size calculator via Actions menu — totals size and count under a prefix
- Added: GetObjectAttributes (GET /{bucket}/{key}?attributes) — ETag, StorageClass, ObjectSize,
  ObjectParts; required by AWS CLI v2, SDK v3, Mountpoint S3
- Added: PutObject conditional write (If-None-Match: *) — returns 412 PreconditionFailed if object
  exists; required by Terraform state backends and distributed lock managers
- Added: Real GetBucketLogging/PutBucketLogging — entries buffered and delivered asynchronously to
  target bucket in AWS S3 access log format (5-min flush, 100-entry trigger)
- Added: Real GetBucketEncryption/PutBucketEncryption/DeleteBucketEncryption — persistent SSE config
  per bucket; previously always returned 404
- Added: PublicAccessBlock enforcement — IgnorePublicAcls/RestrictPublicBuckets now consulted before
  ACL evaluation (previously stored but never checked)
- Fixed: Global encryption not applied when bucket had no explicit PutBucketEncryption call
- Fixed: x-amz-server-side-encryption header missing on GetObject, HeadObject, PutObject
- Fixed: SigV2 used SHA256+hex instead of required SHA1+base64 — all V2 presigned URLs rejected
- Fixed: SigV2 CanonicalizedResource omitted sub-resource query params (versionId, acl, etc.)
- Fixed: Bucket policy Condition blocks silently skipped — full evaluator implemented
  (StringEquals/Like, IpAddress/CIDR, Bool, Arn, Numeric operators)
- Fixed: Bucket policy Principal null granted access to all users
- Fixed: DeleteBucket bypassed Object Lock on versioned buckets via /.versions/ path classification
- Fixed: Console port (8081) missing all security headers (CSP, X-Frame-Options, nosniff)
- Fixed: InternalError responses leaked internal filesystem paths to S3 clients
- Fixed: 3 data races: metrics collector bool flag, handleTrace goroutine, SSE test ResponseRecorder
- Fixed: Object detail view delete triggered back-navigation before confirmation resolved
- Fixed: tenantId not forwarded to ACL/versions API calls and modal components
- Fixed: Object detail view breadcrumb segments all navigated to bucket root
- Fixed: Object detail view tab/field labels hardcoded in Spanish; full i18n applied
- Changed: Go and npm dependencies updated to latest versions

* Mon Mar 17 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.0.0-1
- Version 1.0.0 - First stable release
- UI: Complete frontend redesign — floating layout, collapsible sidebar (icon-only/full, localStorage),
  new light mode theme (white cards on slate-200), semantic CSS tokens replacing all hardcoded gray
  pairs, compact S3-style table rows, standardized page headers
- Added: Folder upload in bucket browser via drag-and-drop (DataTransfer.webkitGetAsEntry, all browsers)
  and showDirectoryPicker browse button (Chrome/Edge); full path tree preserved as S3 key prefix;
  upload modal has Files/Folder tabs, styled drag zone, collapsible preview after file selection
- Added: S3 POST presigned URLs (HTML form upload) with V4/V2 signature validation, policy expiration,
  content-type/prefix/length-range conditions, success_action_redirect/status, x-amz-meta-* fields
- Added: Bucket notifications now dispatched as webhooks — PutBucketNotification/GetBucketNotification
  were no-ops; now persisted and evaluated after PutObject/DeleteObject/CopyObject/CompleteMultipart;
  SNS/SQS/Lambda ARN values treated as HTTP webhook endpoints; SSRF-blocking dialer applied
- Added: Per-bucket CORS rules now enforced on actual requests (previously stored but ignored);
  bucketCORSMiddleware handles OPTIONS preflight before auth
- Added: Lifecycle Expiration.Days/Date rules now executed — expires objects or creates delete markers
  on versioned buckets; AbortIncompleteMultipartUpload rules now abort stale uploads past DaysAfterInitiation
- Added: Multipart ETag now spec-compliant: hex(MD5(raw_binary_MD5_part1||...||raw_N))-N
  (was MD5 of concatenated hex strings); enables aws s3 sync --checksum verification
- Fixed: Veeam B&R: HEAD / returned 404 — now 200 with S3-compatible headers
- Fixed: Veeam B&R: x-amz-bucket-region header missing from HeadBucket and GetBucketLocation
- Fixed: Veeam B&R: Object Lock default retention now optional; HeadObject/PutObjectRetention
  with ?versionId returned 404 — now resolved; SOSAPI capacity.xml reported 0 for tenants without quota
- Fixed: Object Lock: enabling Object Lock now auto-enables versioning; legal hold/retention now
  stored at per-version key (previously only at latest-version key, allowing locked-version deletion);
  PutObjectLockConfiguration with no <Rule> now clears default retention (was 400 MalformedXML)
- Fixed: Security BUG-25 (CRITICAL) SSRF via webhook delivery — now uses ssrfBlockingClient()
- Fixed: Security BUG-26 (HIGH) no URL validation on notification webhook endpoints
- Fixed: Security BUG-27 (MEDIUM) open redirect via success_action_redirect (javascript:/data: blocked)
- Fixed: Metrics throughput cards always showed zero — RecordThroughput never called; fixed in TracingMiddleware
- Fixed: Refresh token discarded after 2FA and OAuth/SSO login — sessions expired after 15 min
- Fixed: Audit logs export only fetched visible page; stats showed per-page counts; CSV timestamp split by comma
- Fixed: Cluster: replicated buckets listed once per node; BucketAggregator now deduplicates by (TenantID, Name)
- Fixed: Static website error document not persisted; unconfigured endpoints return 403 instead of 404
- Fixed: Clean URL shares (non-presigned) returning 403 on S3 API
- Changed: Per-request S3 trace logs moved from Info to Debug level
- Changed: All action buttons use shared Button component — consistent style across all pages

* Fri Mar 07 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.0.0-0.rc1
- Version 1.0.0-rc1 - First release candidate: security audit, AES-256-GCM encryption,
  CSR-based cluster TLS, SSRF hardening, frontend code splitting
- Security CRITICAL: AES-256-CTR replaced with AES-256-GCM (authenticated encryption)
- Security CRITICAL: Cluster CA private key no longer transmitted on node join (CSR flow)
- Security HIGH: 6 cluster handlers missing isGlobalAdmin check — fixed
- Security HIGH: SSRF protection on webhooks, HTTP logging, replication endpoints
- Security HIGH: Path traversal via backslash on Windows filesystem backend — fixed
- Security HIGH: Replication credentials now encrypted at rest (AES-256-GCM)
- Security HIGH: HMAC nonce replaced with crypto/rand (was time.Now().UnixNano())
- Security HIGH: Infinite proxy loop prevented via X-MaxIOFS-Proxied header
- Security MEDIUM: OAuth CSRF state validation, CORS allowlist, multipart part cap
- Security MEDIUM: Auth cookies Secure+SameSite=Strict, HTML sanitizer rewrite, XSS fix
- Changed: Frontend JS bundle -45% via React.lazy code splitting (1003->550 kB)
- Changed: Debian/RPM packages auto-restart service after upgrade
- Fixed: Mobile sidebar auto-closes after navigation

* Mon Mar 02 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 1.0.0-1
- Version 1.0.0-beta - First major release: Pebble engine, object integrity, maintenance mode,
  SMTP alerts, cluster resilience, full i18n, audit object events, async audit writes
- Changed: Replaced BadgerDB with Pebble for metadata (crash-safe WAL, no CGO)
- Added: Object Integrity Verification with background scrubber and corruption alerts
- Added: Maintenance Mode enforcement across S3 and Console APIs
- Added: SMTP email notifications system with 3-mode TLS support
- Added: Disk and quota alert monitoring (SSE + email on threshold escalation)
- Added: Audit object operation events and structured forwarding to external log targets
- Fixed: Audit SQLite SQLITE_BUSY under concurrent load (async batched writer + WAL mode)
- Fixed: Large file multipart upload 5 cascading bugs
- Fixed: Virtual-hosted-style S3 requests (bucket in subdomain)
- Fixed: Bucket metrics under-reported under concurrent load (sync.Mutex replaces OCC)
- Fixed: RecalculateBucketStats ignored tenant prefix, always returning 0 for tenant buckets.
  Now builds full tenantID/bucketName path; global buckets (no tenant) unaffected.
- Added: Admin endpoint POST /buckets/{bucket}/recalculate-stats to resync bucket counters
  from Pebble scan. Requires admin role, supports ?tenantId= for global admins.
- Removed: Test TestHandleTestLogOutput (called non-existent handler, caused compilation failure)
- Tests: TestRecalculateBucketStats_GlobalBucket (global bucket path), updated tenant path tests

* Wed Feb 19 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 0.9.1-1
- Version 0.9.1-beta - Security hardening, cluster UX, external logging targets
- Added: External syslog targets with full CRUD API (7 new endpoints, SQLite storage)
- Added: Syslog TLS and RFC 5424 structured data format support
- Added: Lock-free log dispatch via atomic.Pointer (eliminates Reconfigure deadlock)
- Added: Frontend LoggingTargets component in Settings > Logging
- Added: Cluster Join UI, Add Node with credentials, token display modal
- Added: Cluster token endpoint (GET /cluster/token, global admin only)
- Added: Local node label "(This node)" with hidden delete button
- Removed: Legacy syslog/HTTP runtime code (~150 lines of dead code)
- Fixed: 12 tenant isolation vulnerabilities across console API handlers
- Fixed: IDP handlers tenant scoping, user/access-key/bucket-permission auth checks
- Fixed: queryTenantID override restricted to global admins
- Fixed: Frontend IDP tenant selector and tenant name resolution
- Fixed: Cluster self-deletion, already-clustered node check, bucket counts hardcoded to 0

* Mon Feb 17 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 0.9.0-1
- Version 0.9.0-beta
- Identity Provider System: LDAP/AD and OAuth2/OIDC with Google/Microsoft presets
- SSO login flow with auto-provisioning via group-to-role mappings
- IDP Console API with 20+ endpoints, LDAP browser, group mappings
- Tombstone-based cluster deletion sync prevents entity resurrection
- Cluster sync for all 6 entity types with delete propagation
- JWT secret persistence across restarts (sessions survive server restart)
- Cluster JWT secret synchronization (nodes share JWT key on join)
- CRITICAL: JWT signature verification, CORS fix, rate limiting IP spoofing fix
- CRITICAL: JWT signing used wrong key (secret_key instead of jwt_secret)
- LDAP/OAuth secrets encrypted at rest with AES-256-GCM
- Fixed Docker env vars silently ignored (wrong Viper naming convention)
- Fixed session invalidation on server restart
- Dead code cleanup and 200+ new tests

* Fri Feb 07 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 0.8.0-1
- Version 0.8.0-beta
- Object Filters & Advanced Search with server-side filtering
- Backend test coverage at practical ceiling
- S3 API headers corrected for VEEAM compatibility
- Cluster production hardening and security fixes
- Version check notification badge for global admins
- Fixed dark mode toggle freeze and persistence to user profile

* Sun Jan 05 2026 Aluisco Ricardo <aluisco@maxiofs.com> - 0.7.0-1
- Version 0.7.0
- CRITICAL FIX: RPM packages now preserve /etc/maxiofs/config.yaml
- Improved packaging to prevent encryption key loss on upgrades
- Added comprehensive post-installation messages
- Enhanced security with proper file permissions

* Fri Nov 01 2025 Aluisco Ricardo <aluisco@maxiofs.com> - 0.6.2-1
- Version 0.6.2-beta
- Full S3 API compatibility
- Server-side encryption
- Multi-tenancy support
- Web console
