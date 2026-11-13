// SPDX-License-Identifier: LGPL-3.0-or-later
// Multi-arch image steps for Dockerfile.agent (waagent + the dsh manager),
// appended to the test-and-build workflow so they run only after the Go
// suite has passed (serial steps).
//
//   pull_request  build both arches, push nothing (catches Dockerfile.agent
//                 and dsh/package-lock.json breakage before it reaches main)
//   push to main  publish :latest, unsigned (a moving target)
//   release       publish the semver tags with an SBOM and a cosign
//                 signature
//
// Operator prerequisites (one-time):
//   - The Crow server has a GitHub forge (CROW_FORGES with a github entry and
//     its OAuth app), the owner's GitHub account is linked in Crow, and the
//     repo is enabled there; Crow then installs the GitHub webhook itself.
//   - CROW_PLUGINS_PRIVILEGED lists codefloe.com/crow-plugins/docker-buildx
//     (tagless), as for idp-register.
//   - Repo secret `ghcr_token`: a GitHub personal access token (classic)
//     with write:packages, of the repo owner (CI_REPO_OWNER) or, for an
//     organisation repo, of a member who may publish its packages. Restrict
//     it to lib.buildxPlugin (plugins_only + allowed_plugins) so a
//     `commands:` step cannot read it.
//   - Repo secrets `cosign_private_key` / `cosign_password`: the key pair of
//     gobro/simple-git-server and gobro/idp-register (cosign.pub here is the
//     same public key), so one key verifies all our images.
//   - The first push creates a private package on ghcr.io; make it public
//     there, or log the VPS in to ghcr.io, before deploying it.
local lib = import 'lib.libsonnet';

local base = {
  repo: lib.imageRepo,
  registry: lib.registry,
  dockerfile: 'Dockerfile.agent',
  platforms: std.join(',', ['linux/' + arch for arch in lib.imageArches]),
  compression: 'zstd',
  compression_level: lib.zstdLevel,
  // Crow joins list settings with commas and the plugin splits them again,
  // so a comma inside an entry is escaped with one backslash (plugin-lib
  // StringSliceConfig{Delimiter: ",", EscapeString: "\\"}). A missing
  // directory on the first run is only a buildx warning.
  cache_from: ['type=local\\,src=' + lib.buildxCacheDir],
  cache_to: 'type=local,dest=' + lib.buildxCacheDir + '-new,mode=max,compression=zstd,compression-level=' + lib.zstdLevel,
};

// Swap the cache buildx just exported in for the one it read, before Crow
// saves the workspace cache at the end of the workflow. Exporting into the
// source directory instead would keep every old blob forever.
local rotateCache = {
  name: 'rotate-buildx-cache',
  image: lib.alpineImage,
  commands: [
    'if [ -d %(dir)s-new ]; then rm -rf %(dir)s && mv %(dir)s-new %(dir)s; fi' % { dir: lib.buildxCacheDir },
  ],
};

local credentials = {
  username: lib.registryUser,
  password: { from_secret: 'ghcr_token' },
};

// Release-only extras, as in idp-register: an SPDX SBOM attestation and the
// plugin's built-in cosign signing of the index and every child manifest.
local releaseSettings = {
  sbom: 'true',
  cosign: true,
  'cosign-key': { from_secret: 'cosign_private_key' },
  'cosign-password': { from_secret: 'cosign_password' },
};

// auto_tag derives the tags from CI_COMMIT_REF: `latest` for the default
// branch, the semver set (1.2.3, 1.2, 1) for refs/tags/v1.2.3. VERSION is
// baked into the org.opencontainers.image.version label and main.version.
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
    publish('publish-main', '${CI_COMMIT_SHA}', { event: 'push', branch: 'main' }),
    // Releases, not bare tag pushes, publish: publishing a GitHub release
    // for a new tag also pushes the tag, and only the release should build.
    publish('publish-release', '${CI_COMMIT_TAG}', { event: 'release' }) + {
      settings+: releaseSettings,
    },
    rotateCache {
      when: [
        { event: 'pull_request' },
        { event: 'push', branch: 'main' },
        { event: 'release' },
      ],
    },
  ],
}
