// SPDX-License-Identifier: LicenseRef-MITNC-1.0
// gofmt, vet and the race-enabled tests, then the image steps.
local image = import 'image.libsonnet';
local lib = import 'lib.libsonnet';

{
  labels: lib.labels,
  // `tag`, not `release`: GitHub release events never reach Crow.
  when: [
    { event: ['push', 'pull_request', 'tag', 'manual'] },
  ],

  cache: [lib.goCache],

  steps: [
    {
      name: 'go',
      image: lib.goImage,
      environment: lib.goCacheEnv,
      commands: [
        'test -z "$(gofmt -l *.go cmd llm examples)"'
        + ' || { gofmt -l *.go cmd llm examples; exit 1; }',
        'go vet ./...',
        'go test -race ./...',
      ],
    },
  ] + image.steps,
}
