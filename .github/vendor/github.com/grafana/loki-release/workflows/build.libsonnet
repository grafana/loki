local common = import 'common.libsonnet',
      job = common.job,
      step = common.step,
      releaseStep = common.releaseStep,
      releaseLibStep = common.releaseLibStep;
local runner = import 'runner.libsonnet',
      r = runner.withDefaultMapping();

{
  image: function(
    name,
    path,
    dockerfile='Dockerfile',
    context='release',
    platform=[
      r.forPlatform('linux/amd64'),
      r.forPlatform('linux/arm64'),
      r.forPlatform('linux/arm'),
    ]
        )
    job.new('${{ matrix.runs_on }}')
    + job.withStrategy({
      'fail-fast': true,
      matrix: {
        include: platform,
      },
    })
    + job.withPermissions({
      contents: 'write',
      'id-token': 'write',
      'pull-requests': 'write',
    })
    + job.withSteps([
      common.fetchReleaseLib,
      common.fetchReleaseRepo,
      common.setupNode,
      common.enableCorepack,

      step.new('Set up Docker buildx', 'docker/setup-buildx-action@b5ca514318bd6ebac0fb2aedd5d36ec1b5c232a2'),  // v3
      step.new('Login to DockerHub', 'grafana/shared-workflows/actions/dockerhub-login@3e6b757dee9d45b7c1b16d7f53b8cab2c9532ccb'),  // dockerhub-login/v3.0.0

      releaseStep('Parse image platform')
      + step.withId('platform')
      + step.withRun(|||
        mkdir -p images

        platform="$(echo "${{ matrix.arch }}" | sed "s/\(.*\)\/\(.*\)/\1-\2/")"
        echo "platform=${platform}" >> $GITHUB_OUTPUT
        echo "platform_short=$(echo ${{ matrix.arch }} | cut -d / -f 2)" >> $GITHUB_OUTPUT
      |||),

      step.new('Build and export', 'docker/build-push-action@14487ce63c7a62a4a324b0bfb37086795e31c6c1')  // v6
      + step.withTimeoutMinutes('${{ fromJSON(env.BUILD_TIMEOUT) }}')
      + step.withIf('${{ fromJSON(needs.version.outputs.pr_created) }}')
      + step.withEnv({
        IMAGE_TAG: '${{ needs.version.outputs.version }}',
      })
      + step.with({
        context: context,
        file: 'release/%s/%s' % [path, dockerfile],
        platforms: '${{ matrix.arch }}',
        tags: '${{ env.IMAGE_PREFIX }}/%s:${{ needs.version.outputs.version }}-${{ steps.platform.outputs.platform_short }}' % [name],
        outputs: 'type=docker,dest=release/images/%s-${{ needs.version.outputs.version}}-${{ steps.platform.outputs.platform }}.tar' % name,
        'build-args': |||
          IMAGE_TAG=${{ needs.version.outputs.version }}
          GO_VERSION=${{ env.GO_VERSION }}
        |||,
      }),

      step.new('Login to GAR', 'grafana/shared-workflows/actions/login-to-gar@12c87e5aa323694c820c1ff3d8e47e8237e05136'),
      releaseStep('upload artifacts')
      + step.withIf('${{ fromJSON(needs.version.outputs.pr_created) }}')
      + step.withEnv({
        path: 'images/%s-${{ needs.version.outputs.version}}-${{ steps.platform.outputs.platform }}.tar' % name,
      })
      + step.withRun(|||
        gcloud artifacts generic upload \
          --project="grafanalabs-dev" \
          --repository="generic-${{ env.GAR_REPO_SLUG }}-dev" \
          --location="us" \
          --source=${{ env.path }} \
          --package=images \
          --version=${{ github.sha }}
      |||),
    ]),

  weeklyImage: function(
    name,
    path,
    dockerfile='Dockerfile',
    context='release',
    platform=[
      r.forPlatform('linux/amd64'),
      r.forPlatform('linux/arm64'),
      r.forPlatform('linux/arm'),
    ]
              )
    job.new('${{ matrix.runs_on }}')
    + job.withStrategy({
      'fail-fast': true,
      matrix: {
        include: platform,
      },
    })
    + job.withOutputs({
      image_name: '${{ steps.weekly-version.outputs.image_name }}',
      image_tag: '${{ steps.weekly-version.outputs.image_version }}',
      image_digest_linux_amd64: '${{ steps.digest.outputs.digest_linux_amd64 }}',
      image_digest_linux_arm64: '${{ steps.digest.outputs.digest_linux_arm64 }}',
      image_digest_linux_arm: '${{ steps.digest.outputs.digest_linux_arm }}',
    })
    + job.withSteps([
      common.fetchReleaseLib,
      common.fetchReleaseRepo,
      common.setupNode,
      common.enableCorepack,

      step.new('Set up Docker buildx', 'docker/setup-buildx-action@b5ca514318bd6ebac0fb2aedd5d36ec1b5c232a2'),  // v3
      step.new('Login to DockerHub', 'grafana/shared-workflows/actions/dockerhub-login@3e6b757dee9d45b7c1b16d7f53b8cab2c9532ccb'),  // dockerhub-login/v3.0.0
      step.new('Login to GAR', 'grafana/shared-workflows/actions/login-to-gar@12c87e5aa323694c820c1ff3d8e47e8237e05136')  // v1.0.2
      + step.with({ registry: 'us-docker.pkg.dev' }),

      releaseStep('Get weekly version')
      + step.withId('weekly-version')
      + step.withRun(|||
        version=$(./tools/image-tag)
        echo "image_version=$version" >> $GITHUB_OUTPUT
        echo "image_name=${{ env.IMAGE_PREFIX }}/%(name)s" >> $GITHUB_OUTPUT
        echo "image_full_name=${{ env.IMAGE_PREFIX }}/%(name)s:$version" >> $GITHUB_OUTPUT
      ||| % { name: name }),

      releaseStep('Parse image platform')
      + step.withId('platform')
      + step.withRun(|||
        platform="$(echo "${{ matrix.arch }}" | sed "s/\(.*\)\/\(.*\)/\1-\2/")"
        echo "platform=${platform}" >> $GITHUB_OUTPUT
        echo "platform_short=$(echo ${{ matrix.arch }} | cut -d / -f 2)" >> $GITHUB_OUTPUT
      |||),

      step.new('Build and push', 'docker/build-push-action@14487ce63c7a62a4a324b0bfb37086795e31c6c1')  // v6
      + step.withId('build-push')
      + step.withTimeoutMinutes('${{ fromJSON(env.BUILD_TIMEOUT) }}')
      + step.with({
        context: context,
        file: '%s/%s/%s' % [context, path, dockerfile],
        platforms: '${{ matrix.arch }}',
        provenance: true,
        outputs: 'push-by-digest=true,type=image,name=${{ steps.weekly-version.outputs.image_name }},push=true',
        tags: '${{ steps.weekly-version.outputs.image_name }}',
        'build-args': |||
          IMAGE_TAG=${{ steps.weekly-version.outputs.image_version }}
          GO_VERSION=${{ env.GO_VERSION }}
        |||,
      }),

      releaseStep('Process image digest')
      + step.withId('digest')
      + step.withEnv({
        OUTPUTS_DIGEST: '${{ steps.build-push.outputs.digest }}',
      })
      + step.withRun(|||
        arch=$(echo ${{ matrix.arch }} | tr "/" "_")
        echo "digest_$arch=$OUTPUTS_DIGEST" >> $GITHUB_OUTPUT
      |||),
    ]),

  dockerPlugin: function(
    name,
    path,
    buildImage,
    dockerfile='Dockerfile',
    context='release',
    platform=[
      r.forPlatform('linux/amd64'),
      r.forPlatform('linux/arm64'),
    ]
               )
    job.new('${{ matrix.runs_on }}')
    + job.withPermissions({
      'id-token': 'write',
    })
    + job.withStrategy({
      'fail-fast': true,
      matrix: {
        include: platform,
      },
    })
    + job.withSteps([
      common.fetchReleaseLib,
      common.fetchReleaseRepo,
      common.setupNode,
      common.enableCorepack,

      step.new('Set up QEMU', 'docker/setup-qemu-action@29109295f81e9208d7d86ff1c6c12d2833863392'),  // v3
      step.new('set up docker buildx', 'docker/setup-buildx-action@b5ca514318bd6ebac0fb2aedd5d36ec1b5c232a2'),  //v3
      step.new('Login to DockerHub', 'grafana/shared-workflows/actions/dockerhub-login@3e6b757dee9d45b7c1b16d7f53b8cab2c9532ccb'),  // dockerhub-login/v3.0.0

      releaseStep('parse image platform')
      + step.withId('platform')
      + step.withRun(|||
        mkdir -p images
        mkdir -p plugins

        platform="$(echo "${{ matrix.arch}}" |  sed  "s/\(.*\)\/\(.*\)/\1-\2/")"
        echo "platform=${platform}" >> $GITHUB_OUTPUT
        echo "platform_short=$(echo ${{ matrix.arch }} | cut -d / -f 2)" >> $GITHUB_OUTPUT
        if [[ "${platform}" == "linux/arm64" ]]; then
          echo "plugin_arch=-arm64" >> $GITHUB_OUTPUT
        else
          echo "plugin_arch=" >> $GITHUB_OUTPUT
        fi
      |||),

      step.new('Build and export', 'docker/build-push-action@14487ce63c7a62a4a324b0bfb37086795e31c6c1')  // v6
      + step.withTimeoutMinutes('${{ fromJSON(env.BUILD_TIMEOUT) }}')
      + step.withIf('${{ fromJSON(needs.version.outputs.pr_created) }}')
      + step.with({
        context: context,
        file: 'release/%s/%s' % [path, dockerfile],
        platforms: '${{ matrix.arch }}',
        push: false,
        tags: '${{ env.IMAGE_PREFIX }}/%s:${{ needs.version.outputs.version }}-${{ steps.platform.outputs.platform_short }}' % [name],
        outputs: 'type=local,dest=release/plugins/%s-${{ needs.version.outputs.version}}-${{ steps.platform.outputs.platform }}' % name,
        'build-args': |||
          %s
        ||| % std.rstripChars(std.lines([
          'IMAGE_TAG=${{ needs.version.outputs.version }}',
          'GOARCH=${{ steps.platform.outputs.platform_short }}',
          ('BUILD_IMAGE=%s' % buildImage),
        ]), '\n'),
      }),

      step.new('compress rootfs')
      + step.withIf('${{ fromJSON(needs.version.outputs.pr_created) }}')
      + step.withEnv({
        OUTPUTS_VERSION: '${{ needs.version.outputs.version }}',
        OUTPUTS_PLATFORM: '${{ steps.platform.outputs.platform }}',

      })
      + step.withRun(|||
        tar -cf release/plugins/%s-${OUTPUTS_VERSION}-${OUTPUTS_PLATFORM}.tar \
        -C release/plugins/%s-${OUTPUTS_VERSION}-${OUTPUTS_PLATFORM} \
        .
      ||| % [name, name]),

      step.new('Login to GAR', 'grafana/shared-workflows/actions/login-to-gar@12c87e5aa323694c820c1ff3d8e47e8237e05136'),
      releaseStep('upload artifacts')
      + step.withIf('${{ fromJSON(needs.version.outputs.pr_created) }}')
      + step.withEnv({
        path: 'plugins/%s-${{ needs.version.outputs.version}}-${{ steps.platform.outputs.platform }}.tar' % name,
      })
      + step.withRun(|||
        gcloud artifacts generic upload \
          --project="grafanalabs-dev" \
          --repository="generic-${{ env.GAR_REPO_SLUG }}-dev" \
          --location="us" \
          --source=${{env.path}} \
          --package=plugins \
          --version=${{ github.sha }}
      |||),
    ]),

  version:
    job.new()
    + job.withPermissions({
      contents: 'write',
      'pull-requests': 'write',
      'id-token': 'write',
    })
    + job.withSteps([
      common.fetchReleaseLib,
      common.fetchReleaseRepo,
      common.setupNode,
      common.enableCorepack,
      common.extractBranchName,
      common.githubAppToken,
      releaseLibStep('get release version')
      + step.withId('version')
      + step.withEnv({
        OUTPUTS_BRANCH: '${{ steps.extract_branch.outputs.branch }}',
        OUTPUTS_TOKEN: '${{ steps.get_github_app_token.outputs.token }}',
      })
      + step.withRun(|||
        yarn install

        if [[ -z "${{ env.RELEASE_AS }}" ]]; then
          yarn exec -- release-please release-pr \
            --consider-all-branches \
            --dry-run \
            --dry-run-output release.json \
            --group-pull-request-title-pattern "chore\${scope}: Release\${component} \${version}" \
            --manifest-file .release-please-manifest.json \
            --pull-request-title-pattern "chore\${scope}: Release\${component} \${version}" \
            --release-type simple \
            --repo-url "${{ env.RELEASE_REPO }}" \
            --separate-pull-requests false \
            --target-branch "$OUTPUTS_BRANCH" \
            --token "$OUTPUTS_TOKEN" \
            --versioning-strategy "${{ env.VERSIONING_STRATEGY }}"
        else
          yarn exec -- release-please release-pr \
            --consider-all-branches \
            --dry-run \
            --dry-run-output release.json \
            --group-pull-request-title-pattern "chore\${scope}: Release\${component} \${version}" \
            --manifest-file .release-please-manifest.json \
            --pull-request-title-pattern "chore\${scope}: Release\${component} \${version}" \
            --release-type simple \
            --repo-url "${{ env.RELEASE_REPO }}" \
            --separate-pull-requests false \
            --target-branch "$OUTPUTS_BRANCH" \
            --token "$OUTPUTS_TOKEN" \
            --release-as "${{ env.RELEASE_AS }}"
        fi

        cat release.json

        if [[ `jq length release.json` -gt 1 ]]; then 
          echo 'release-please would create more than 1 PR, so cannot determine correct version'
          echo "pr_created=false" >> $GITHUB_OUTPUT
          exit 1
        fi

        if [[ `jq length release.json` -eq 0 ]]; then 
          echo "pr_created=false" >> $GITHUB_OUTPUT
        else
          version="$(yarn run --silent get-version)"
          echo "Parsed version: ${version}"
          echo "version=${version}" >> $GITHUB_OUTPUT
          echo "pr_created=true" >> $GITHUB_OUTPUT
        fi
      |||),
    ])
    + job.withOutputs({
      version: '${{ steps.version.outputs.version }}',
      pr_created: '${{ steps.version.outputs.pr_created }}',
    }),

  dist: function(buildImage, skipArm=true, makeTargets=['dist', 'packages'], optionalTargets=[], runsOn='ubuntu-x64')
    job.new(runsOn)
    + job.withPermissions({
      'id-token': 'write',
    })
    + job.withSteps([
      common.fetchReleaseRepo,

      releaseStep('build artifacts')
      + step.withIf('${{ fromJSON(needs.version.outputs.pr_created) }}')
      + step.withEnv({
        BUILD_IN_CONTAINER: false,
        DRONE_TAG: '${{ needs.version.outputs.version }}',
        IMAGE_TAG: '${{ needs.version.outputs.version }}',
        SKIP_ARM: skipArm,
      })
      //TODO: the workdir here is loki specific
      + step.withRun(
        |||
          cat <<EOF | docker run \
            --interactive \
            --env BUILD_IN_CONTAINER \
            --env DRONE_TAG \
            --env IMAGE_TAG \
            --env SKIP_ARM \
            --volume .:/src/loki \
            --workdir /src/loki \
            --entrypoint /bin/sh "%s"
            git config --global --add safe.directory /src/loki
            if echo "%s" | grep -q "golang"; then
              /src/loki/.github/vendor/github.com/grafana/loki-release/workflows/install_workflow_dependencies.sh dist
            fi
            make %s
          EOF
        ||| % [buildImage, buildImage, std.join(' ', makeTargets)]
      ),

      releaseStep('build optional artifacts')
      + step.withContinueOnError()
      + step.withIf('${{ fromJSON(needs.version.outputs.pr_created) }}')
      + step.withEnv({
        BUILD_IN_CONTAINER: false,
        DRONE_TAG: '${{ needs.version.outputs.version }}',
        IMAGE_TAG: '${{ needs.version.outputs.version }}',
      })
      + if std.length(optionalTargets) > 0 then step.withRun(
        |||
          cat <<EOF | docker run \
            --interactive \
            --env BUILD_IN_CONTAINER \
            --env DRONE_TAG \
            --env IMAGE_TAG \
            --volume .:/src/loki \
            --workdir /src/loki \
            --entrypoint /bin/sh "%(image)s"
            git config --global --add safe.directory /src/loki
            if echo "%(image)s" | grep -q "golang"; then
              /src/loki/.github/vendor/github.com/grafana/loki-release/workflows/install_workflow_dependencies.sh dist
            fi
            make %(targets)s
          EOF
        ||| % {
          image: buildImage,
          targets: std.join(' ', optionalTargets),
        }
      ) else step.withRun(
        |||
          echo "Nothing to do"
        |||
      ),

      step.new('Login to GAR', 'grafana/shared-workflows/actions/login-to-gar@12c87e5aa323694c820c1ff3d8e47e8237e05136'),
      releaseStep('upload artifacts')
      + step.withIf('${{ fromJSON(needs.version.outputs.pr_created) }}')
      + step.withEnv({
        path: 'dist/',
      })
      + step.withRun(|||
        gcloud artifacts generic upload \
          --project="grafanalabs-dev" \
          --repository="generic-${{ env.GAR_REPO_SLUG }}-dev" \
          --location="us" \
          --source-directory=${{env.path}} \
          --package=binaries \
          --version=${{ github.sha }}
      |||),
    ])
    + job.withOutputs({
      version: '${{ needs.version.outputs.version }}',
    }),
}
