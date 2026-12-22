---
title: Configure storage
menuTitle: Configure storage 
description: Configuring Loki storage with the Helm Chart.
aliases:
  - ../../../installation/helm/configure-storage/
  - ../../../installation/helm/storage
weight: 500
keywords:
  - object store
  - filesystem
---

# Configure storage

The [HA monolithic](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-ha-monolithic/) and [microservices](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-microservices/) installations require a managed object store such as AWS S3 or Google Cloud Storage, or a self-hosted S3-compatible store. The single-replica [monolithic](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-monolithic/) installation can use the filesystem for storage, but we recommend configuring object storage via a cloud provider or a self-hosted S3-compatible store for production deployments.

This guide assumes Loki will be installed in one of the modes above and that a `values.yaml` has been created.

{{< admonition type="caution" >}}
When deploying Loki using S3 Storage **DO NOT** use the default bucket names; `chunk`, `ruler` and `admin`. Choose a unique name for each bucket. For more information see the following [security update](https://grafana.com/blog/2024/06/27/grafana-security-update-grafana-loki-and-unintended-data-write-attempts-to-amazon-s3-buckets/).
{{< /admonition >}}

## Use a managed object store

1. In the `values.yaml` file, set `loki.storage.type` to `azure`, `gcs`, or `s3`.

1. Configure the storage client under `loki.storage.azure`, `loki.storage.gcs`, or `loki.storage.s3`.

1. Set `loki.storage.bucketNames.chunks` and `loki.storage.bucketNames.ruler` to your bucket or container names.

These values configure the legacy storage clients, which are deprecated. To use the Thanos-based clients instead, refer to the following section.

## Use Thanos object store clients

Loki 4.0 uses object storage clients based on the [Thanos Object Storage Client Go module](https://github.com/thanos-io/objstore) by default, and the legacy storage clients are deprecated. The Helm chart is an exception, because it sets `loki.storage.use_thanos_objstore` to `false`. To use the Thanos-based clients with the chart, you must set this value to `true` yourself.

To convert an existing storage configuration to the new format, refer to [Migrate to Thanos storage clients](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/migrate/migrate-storage-clients/).

1. Enable the Thanos-based clients in `values.yaml`:

   ```yaml
   loki:
     storage:
       use_thanos_objstore: true
       bucketNames:
         chunks: <YOUR_CHUNKS_BUCKET>
         ruler: <YOUR_RULER_BUCKET>
       object_store:
         type: s3  # Valid options: s3, gcs, azure
         # Optional prefix applied to every object key. Use this if multiple
         # Loki installations share the same bucket.
         storage_prefix: <YOUR_OPTIONAL_PREFIX>
         s3:
           endpoint: <YOUR_ENDPOINT>
           region: <YOUR_REGION>
   ```

1. Configure the storage client under `loki.storage.object_store.s3`, `loki.storage.object_store.gcs`, or `loki.storage.object_store.azure`.

## Grant access to S3 via an IAM role without providing credentials

1. Provision an IAM role, policy and S3 bucket as described in [Storage](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/storage/#aws-deployment-s3-single-store).
   - If the Terraform module was used note the annotation emitted by `terraform output -raw annotation`.

1. Add the IAM role annotation to the service account in `values.yaml`:

   ```yaml
   serviceAccount:
     annotations:
       "eks.amazonaws.com/role-arn": "arn:aws:iam::<account id>:role/<role name>"
   ```

1. Configure the storage. Omit the credential fields so the AWS SDK falls back to the role attached to the service account.

   With the legacy storage client:

   ```yaml
   loki:
     storage:
       type: "s3"
       s3:
         region: eu-central-1
       bucketNames:
         chunks: <bucket name>
         ruler: <bucket name>
         admin: <bucket name>  #only needed for GEL installations
   ```

   Note that `endpoint`, `secretAccessKey` and `accessKeyId` have been omitted.

   With the Thanos-based client:

   ```yaml
   loki:
     storage:
       use_thanos_objstore: true
       bucketNames:
         chunks: <bucket name>
         ruler: <bucket name>
         admin: <bucket name>  #only needed for GEL installations
       object_store:
         type: s3
         s3:
           region: eu-central-1
   ```

   Note that `endpoint`, `access_key_id` and `secret_access_key` have been omitted.
