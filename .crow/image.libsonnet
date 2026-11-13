// SPDX-License-Identifier: LGPL-3.0-or-later
// Image steps, run after the Go suite:
//   pull_request  build both arches, push nothing
//   v* tag        publish the semver tags with an SBOM and a cosign signature;
//                 a stable tag also moves :latest
// A push to main runs only the Go suite.
//
// One-time setup:
//   - Crow: a GitHub forge, the owner's GitHub account linked, repo enabled;
//     docker-buildx listed in CROW_PLUGINS_PRIVILEGED.
//   - Repo secret ghcr_token: a classic GitHub token with write:packages,
//     restricted to the buildx plugin.
//   - Repo secrets cosign_private_key / cosign_password: the gobro key pair
//     (cosign.pub).
//   - ghcr.io creates the package private: make it public or log in the VPS.
local lib = import 'lib.libsonnet';

// No layer cache: Crow scopes a cache to the ref that saved it, and only
// tags publish, so a new tag could never restore what the previous one saved.
local base = {
  repo: lib.imageRepo,
  registry: lib.registry,
  dockerfile: 'Dockerfile',
  platforms: std.join(',', ['linux/' + arch for arch in lib.imageArches]),
  compression: 'zstd',
  compression_level: lib.zstdLevel,
  // ghcr.io links the package to the repo through this label. The plugin's
  // auto label reads CI_REMOTE_URL, which Crow does not set.
  labels: ['org.opencontainers.image.source=${CI_REPO_URL}'],
};

local credentials = {
  username: lib.registryUser,
  password: { from_secret: 'ghcr_token' },
};

local releaseSettings = {
  sbom: 'true',
  cosign: true,
  'cosign-key': { from_secret: 'cosign_private_key' },
  'cosign-password': { from_secret: 'cosign_password' },
};

// A tag push, not a GitHub release: Crow's GitHub webhook does not
// subscribe to release events, so `event: release` never fires.
// auto_tag turns v1.2.3 into 1.2.3, 1.2 and 1 (v0.1.3: 0.1.3 and 0.1), and a
// prerelease or build-metadata tag into its exact version only; `tags` are
// added on top. Only a stable tag moves :latest.
// `ref` takes a single glob, hence `evaluate`. Crow evaluates it for every
// event, so it reads CI_COMMIT_REF, which every event sets.
local unstable = 'CI_COMMIT_REF contains "-" || CI_COMMIT_REF contains "+"';
local release(name, condition, extra) = {
  name: name,
  image: lib.buildxPlugin,
  settings: base + credentials + releaseSettings + extra + {
    auto_tag: true,
    build_args: { VERSION: '${CI_COMMIT_TAG}' },
  },
  when: [{ event: 'tag', ref: 'refs/tags/v*', evaluate: condition }],
};

{
  steps: [
    {
      name: 'build-image',
      image: lib.buildxPlugin,
      settings: base + {
        dry_run: true,
        tags: ['pr'],
        build_args: { VERSION: '${CI_COMMIT_SHA}' },
      },
      when: [{ event: 'pull_request' }],
    },
    release('publish-release', 'not (' + unstable + ')', { tags: ['latest'] }),
    release('publish-prerelease', unstable, {}),
  ],
}
