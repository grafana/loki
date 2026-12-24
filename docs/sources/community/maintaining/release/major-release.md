---
title: Prepare Major Release
description: Describes the process to create a workflow for a major release of Grafana Loki.
---

# Prepare Major Release

A major release follows the same process as [minor and patch releases](../prepare-release/), but requires a customised workflow to run on the branch we want to release from.
One reason for this is that we don't do major releases very often, so it is not economical to keep those workflows running all the time. Another reason is that we want to be able to create pre-release version before a major release. These are usually suffixed with `-rc.V`.

To enable the release workflow for a major release, follow the steps below.

1. Edit `./github/release-workflows.jsonnet`
1. Update the `major-release-pr.yml` workflow. For example, the 4.0 release looked like the following:
   ```jsonnet
     'major-release-pr.yml': std.manifestYamlDoc(
       lokiRelease.releasePRWorkflow(
         branches=['release-4.0.0'],
         buildImage=buildImage,
         checkTemplate=checkTemplate,
         distRunsOn='ubuntu-x64',
         distOptionalTargets=['dist/loki-linux-riscv64'],
         golangCiLintVersion=golangCiLintVersion,
         imageBuildTimeoutMin=imageBuildTimeoutMin,
         imageJobs=imageJobs,
         imagePrefix=imagePrefix,
         releaseLibRef=releaseLibRef,
         releaseRepo='grafana/loki',
         skipArm=false,
         skipValidation=false,
         goVersion=goVersion,
         releaseAs='4.0.0-rc.1',
       ) + {
         name: 'Prepare Major Release PR',
       }, false, false
     ),
   ```
1. Make sure the `branches` field is set to the release branch you want to release from.
1. Make sure the `releaseAs` field is set to the version you want to release. Pre-releases ("release candidates") use the `-rc.V` suffix. Every time you want to release a new release candidate from the release branch, the version needs to be increased manually to the next version.
1. Run `make release-workflows` to generate the new workflow. Merge this change to the release branch.
1. After the final `.0` release (e.g. `releaseAs='4.0.0'`), create a new branch from the majore release branch and name it `release-M.0.x`, e.g. `release-4.0.x`. From that point on the patch release workflow takes over.
