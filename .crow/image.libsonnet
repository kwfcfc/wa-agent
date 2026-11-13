// SPDX-License-Identifier: LGPL-3.0-or-later
// Image steps, run after the Go suite:
//   pull_request  build both arches, push nothing
//   push to main  publish :latest, unsigned
//   tag           publish the semver tags with an SBOM and a cosign signature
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
  // Import and export share one directory. On a hit Crow does not save
  // (the key exists), so that export is thrown away; the Dockerfile keeps
  // the Go build cache out of the layers to keep it small.
  // List settings are joined with commas, so an inner comma is escaped.
  cache_from: ['type=local\\,src=' + lib.buildxCacheDir],
  cache_to: 'type=local,dest=' + lib.buildxCacheDir + ',mode=max'
            + ',compression=zstd,compression-level=' + lib.zstdLevel,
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

// auto_tag: `latest` on the default branch, 1.2.3, 1.2 and 1 for v1.2.3.
local publish(name, version, when) = {
  name: name,
  image: lib.buildxPlugin,
  settings: base + credentials + {
    auto_tag: true,
    build_args: { VERSION: version },
  },
  when: [when],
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
    publish('publish-main', '${CI_COMMIT_SHA}',
            { event: 'push', branch: 'main' }),
    // A tag push, not a GitHub release: Crow's GitHub webhook does not
    // subscribe to release events, so `event: release` never fires.
    publish('publish-release', '${CI_COMMIT_TAG}',
            { event: 'tag', ref: 'refs/tags/v*' }) + {
      settings+: releaseSettings,
    },
  ],
}
