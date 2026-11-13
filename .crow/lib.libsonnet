// SPDX-License-Identifier: LGPL-3.0-or-later
// Shared constants for the Crow CI workflows. Same layout as
// gobro/idp-register's .crow/lib.libsonnet, with two differences: the code
// lives on GitHub (our Crow reaches it through its GitHub forge; only CI runs
// here), and the image goes to ghcr.io instead of the Forgejo registry.
local goVersion = '1.26.10';

{
  // The arm64 agent, like idp-register. Dockerfile.agent runs every build
  // stage on BUILDPLATFORM (npm fetches the target's native packages with
  // --os/--cpu, Go cross-compiles) and its final stage only copies, so the
  // amd64 image needs no QEMU.
  labels: { platform: 'linux/arm64' },

  // Pinned to the exact patch release: the docker backend pulls a step image
  // only when it is missing, so a floating tag stays frozen at whatever the
  // agent pulled first. Keep in step with GO_VERSION in Dockerfile and
  // Dockerfile.agent and with the Go of the nix dev shell (nixos-26.05).
  // The Debian variant, not -alpine: `go test -race` needs cgo and gcc.
  goImage: 'golang:' + goVersion,

  registry: 'ghcr.io',
  // The GitHub account (or organisation) that owns the repo also owns the
  // package and logs in to ghcr.io. Crow substitutes CI_REPO_OWNER per
  // pipeline; the image path is lower-cased (`,,`) because image names must
  // be, while the login is case-insensitive. The `ghcr_token` repo secret
  // must belong to an account that may write packages there (see
  // image.libsonnet).
  registryUser: '${CI_REPO_OWNER}',
  imageRepo: 'ghcr.io/${CI_REPO_OWNER,,}/waagent-agent',
  imageArches: ['amd64', 'arm64'],

  // Official Crow buildx plugin, pinned because it runs privileged with the
  // registry and cosign secrets. The server must list it (tagless) in
  // CROW_PLUGINS_PRIVILEGED; it already does for idp-register.
  buildxPlugin: 'codefloe.com/crow-plugins/docker-buildx:2.7.0',

  // Housekeeping steps (the buildx cache rotation in image.libsonnet).
  alpineImage: 'alpine:3.24',

  // Image layer compression (docker-buildx `compression`/`compression_level`,
  // also used for the buildx cache below). BuildKit compresses with
  // klauspost/compress, whose EncoderLevelFromZstd folds zstd levels into four
  // encoders: 0-2 fastest, 3-5 default (the plugin's 3), 6-9 better, 10 and up
  // best, so 10 is already the top and 19 or 22 compress the same. Measured on
  // the 322 MB /opt/dsh layer: level 3 58.9 MB in 0.4 s, level 10 50.1 MB in
  // 4 s, gzip 72.5 MB. Base-image layers stay as pulled (gzip); the plugin
  // does not force recompression. Pulling zstd layers needs Docker 23+.
  zstdLevel: 10,

  // BuildKit's layer cache for Dockerfile.agent. The plugin starts a fresh
  // dockerd every run, so without it each build redoes npm ci and both Go
  // cross-builds: measured 76 s cold, 25 s warm (multi-arch, colima). buildx
  // reads and writes it in the workspace (type=local, client-side), and the
  // Crow cache carries that directory between runs. cache_to writes a new
  // directory that the rotate step swaps in, so the cache holds exactly one
  // build (~470 MB, both arches, mode=max, zstd) instead of growing.
  // Keyed on what decides the expensive layers: Dockerfile.agent (with its
  // exact GO_VERSION and NODE_IMAGE pins, so a bump refreshes the cache) and
  // the dsh manifest and lockfile. A changed key still restores the newest
  // older cache, so only the layers that changed are rebuilt.
  buildxCacheDir: '.cache/buildx',
  buildxCache: {
    key: 'buildx-{{ arch }}-v1-{{ checksum "Dockerfile.agent" "dsh/package.json" "dsh/package-lock.json" }}',
    restore_keys: ['buildx-{{ arch }}-v1-'],
    paths: ['.cache/buildx'],
  },

  // Go build cache (Crow >= 6.11 with CROW_CACHE_BACKEND on the server;
  // without it the section is ignored). Keys are immutable: a cache is saved
  // only under a key that does not exist yet. The module has no dependencies
  // and go.mod rarely changes, so the Go version is in the key: a toolchain
  // bump starts a fresh cache instead of restoring the old one forever.
  // `go ... ./...` skips dot-dirs, and .cache/ is git- and docker-ignored.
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
