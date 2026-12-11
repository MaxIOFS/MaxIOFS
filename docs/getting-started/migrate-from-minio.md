# Migrating from MinIO

Both servers speak S3, so the objects move with an S3 copy tool. Users,
policies and keys are made again: MinIO exports them in a form MaxIOFS does
not import.

## What moves

| | How |
|---|---|
| Objects, current version | `rclone sync` |
| Content-Type, Cache-Control, user metadata | `rclone --metadata` |
| Older versions and delete markers | Not copied |
| Object tags and ACLs | Not copied |
| Retention and legal holds | Not copied. A bucket's default retention applies to each copy, from the day it is made |
| Versioning, Object Lock, lifecycle, CORS, policy, tags of a bucket | Read from MinIO and written to MaxIOFS with `aws s3api` |
| Users and policies | Made again with `aws iam` |
| Access keys | New keys; the secrets of MinIO's cannot be carried over |
| Groups, quotas, replication, notifications | Set again in the console |
| Veeam repositories | Not copied: see [Veeam repositories](#veeam-repositories) |

## 1. Configure the tools

=== "rclone"

    ```ini title="~/.config/rclone/rclone.conf"
    [minio]
    type = s3
    provider = Minio
    access_key_id = MINIO_KEY
    secret_access_key = MINIO_SECRET
    endpoint = https://minio.example.com

    [maxiofs]
    type = s3
    provider = Other
    access_key_id = AKIA...
    secret_access_key = ...
    endpoint = https://s3.example.com
    region = us-east-1
    force_path_style = true
    ```

=== "AWS CLI"

    ```bash
    aws configure --profile minio      # MinIO's key and secret
    aws configure --profile maxiofs    # a MaxIOFS administrator's key and secret
    src="--profile minio --endpoint-url https://minio.example.com"
    dst="--profile maxiofs --endpoint-url https://s3.example.com"
    ```

## 2. Users and policies

On MinIO, list the users, the policies and who has each:

```bash
mc admin user ls minio
mc admin policy ls minio
mc admin policy info minio team-rw          # each policy of your own
mc admin policy entities minio --user alice
```

Save each policy of your own as a JSON file, its `Version` and `Statement`.
MinIO's `admin:*` actions mean nothing to MaxIOFS: leave them out. A policy
with `Condition` is refused. Then, on MaxIOFS:

```bash
arn=$(aws iam $dst create-policy --policy-name team-rw \
  --policy-document file://team-rw.json --query Policy.Arn --output text)
aws iam $dst create-user --user-name alice
aws iam $dst attach-user-policy --user-name alice --policy-arn "$arn"
aws iam $dst create-access-key --user-name alice
```

Users land in the tenant of the key that creates them. Give each application
its new key. Users can also be made in the console: see
[Users, Groups and Tenants](../console/users.md).

## 3. Buckets and their settings

Create each bucket. A bucket with Object Lock on MinIO is created with it,
which turns its versioning on:

```bash
aws s3api create-bucket $dst --bucket photos
aws s3api create-bucket $dst --bucket records --object-lock-enabled-for-bucket
```

Copy each setting the bucket has on MinIO; skip one MinIO answers with an
error or nothing:

```bash
b=photos
aws s3api get-bucket-versioning $src --bucket $b > versioning.json
aws s3api put-bucket-versioning $dst --bucket $b --versioning-configuration file://versioning.json

aws s3api get-bucket-lifecycle-configuration $src --bucket $b --query '{Rules: Rules}' > lifecycle.json
aws s3api put-bucket-lifecycle-configuration $dst --bucket $b --lifecycle-configuration file://lifecycle.json

aws s3api get-bucket-cors $src --bucket $b > cors.json
aws s3api put-bucket-cors $dst --bucket $b --cors-configuration file://cors.json

aws s3api get-bucket-policy $src --bucket $b --query Policy --output text > policy.json
aws s3api put-bucket-policy $dst --bucket $b --policy file://policy.json

aws s3api get-bucket-tagging $src --bucket $b > tags.json
aws s3api put-bucket-tagging $dst --bucket $b --tagging file://tags.json

aws s3api get-object-lock-configuration $src --bucket $b --query ObjectLockConfiguration > lock.json
aws s3api put-object-lock-configuration $dst --bucket $b --object-lock-configuration file://lock.json
```

Set the default retention before copying the objects: each copy takes it.
A bucket policy with a condition other than `aws:SourceIp` or
`aws:SecureTransport` is refused (`MalformedPolicy`): see
[S3 Compatibility](../reference/s3-compatibility.md).

## 4. Copy the objects

```bash
rclone sync minio:photos maxiofs:photos --metadata --transfers 16 --progress
rclone check minio:photos maxiofs:photos
```

- `sync` deletes from the destination what the source does not have. Into a
  bucket with objects of its own, use `rclone copy`.
- `rclone check` compares sizes and MD5s. An object written in parts has no
  MD5 to compare; rclone checks its size and says so.
- Run `sync` again just before the switch, to copy what changed meanwhile.
- `mc mirror minio/photos maxiofs/photos` copies the same way, with the same
  limits.

## 5. Switch the clients

Point each application at MaxIOFS, with its new key. MaxIOFS serves path
style and virtual-hosted style: see
[Path style and virtual-hosted style](../s3/tools.md#path-style-and-virtual-hosted-style).
Keep MinIO, without writes, until the applications work.

## Veeam repositories

Do not copy a Veeam bucket with rclone or mc: the copies lose the retention
Veeam set on each object. Add MaxIOFS as a new repository
([Veeam](../integrations/veeam.md)) and point the jobs at it. Move the backups
with Veeam's own tools, where your version allows it, or keep the MinIO
repository until its restore points expire.

## Help with the migration

Prefer somebody else to do it? Migrations are a paid service of the author:
see [Professional support](../support.md#professional-support).
