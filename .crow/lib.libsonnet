// SPDX-License-Identifier: LicenseRef-MITNC-1.0
// Shared constants for the Crow CI workflows (layout as in
// gobro/idp-register). The code is on GitHub, reached through Crow's GitHub
// forge; the image goes to ghcr.io.
local goVersion = '1.26.10';

{
  // The Dockerfile builds every stage on BUILDPLATFORM, so the arm64 agent
  // produces both arches without QEMU.
  labels: { platform: 'linux/arm64' },

  // Exact tag, because the docker backend never re-pulls a floating one;
  // Debian rather than alpine, because -race needs cgo. Keep in step with
  // GO_VERSION in the Dockerfile and with the nix dev shell.
  goImage: 'golang:' + goVersion,

  registry: 'ghcr.io',
  // The repo owner logs in and owns the package, which is named after the
  // repo (owner/name); image names are lower case.
  registryUser: '${CI_REPO_OWNER}',
  imageRepo: 'ghcr.io/${CI_REPO,,}',
  imageArches: ['amd64', 'arm64'],

  // Pinned: it runs privileged (CROW_PLUGINS_PRIVILEGED) with our secrets.
  buildxPlugin: 'codefloe.com/crow-plugins/docker-buildx:2.7.0',

  // BuildKit maps zstd levels 10-22 to the same, best, encoder.
  zstdLevel: 10,

  // Saved by pushes to main, restored by tags and pull requests too.
  // go.mod rarely changes, so the Go version is part of the key.
  goCache: {
    key: 'go-{{ arch }}-' + goVersion + '-v1-{{ checksum "go.mod" }}',
    restore_keys: ['go-{{ arch }}-' + goVersion + '-v1-'],
    paths: ['.cache/go-mod', '.cache/go-build'],
  },
  goCacheEnv: {
    GOMODCACHE: '${CI_WORKSPACE}/.cache/go-mod',
    GOCACHE: '${CI_WORKSPACE}/.cache/go-build',
  },
}
