// SPDX-License-Identifier: LGPL-3.0-or-later
// test-and-build workflow: gofmt, vet and the race-enabled Go suite, then
// the Dockerfile.agent image steps (image.libsonnet): a dry-run build on pull
// requests, :latest on pushes to main, signed semver tags on releases.
local image = import 'image.libsonnet';
local lib = import 'lib.libsonnet';

{
  labels: lib.labels,
  // `release`, not `tag`: creating a release with a new tag emits both, and
  // listening to `tag` too would test the same commit twice.
  when: [
    { event: ['push', 'pull_request', 'release', 'manual'] },
  ],

  // Go caches for the `go` step, BuildKit's layer cache for the image steps
  // (see lib.libsonnet for keys and the CROW_CACHE_BACKEND prerequisite).
  cache: [lib.goCache, lib.buildxCache],

  steps: [
    {
      name: 'go',
      image: lib.goImage,
      environment: lib.goCacheEnv,
      commands: [
        'test -z "$(gofmt -l *.go cmd llm examples)" || { gofmt -l *.go cmd llm examples; exit 1; }',
        'go vet ./...',
        // llm/acp's tests run the test binary itself as a fake ACP agent;
        // TestLive skips without ACP_LIVE_CMD, so nothing calls a model.
        'go test -race ./...',
      ],
    },
  ] + image.steps,
}
