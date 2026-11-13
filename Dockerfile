# syntax=docker/dockerfile:1
# SPDX-License-Identifier: LGPL-3.0-or-later
# waagent with dsh (DeepSeek Harness) as its ACP agent.
#   docker build -t wa-agent .
#   docker buildx build --platform linux/amd64,linux/arm64 \
#     -t registry/wa-agent:1.0 --push .
# Every RUN executes on the build platform (npm and Go target the platform
# being built), so multi-arch builds need no emulation.

# Exact versions; they also key the CI layer cache (.crow/lib.libsonnet).
ARG GO_VERSION=1.26.10
ARG NODE_IMAGE=node:24.22.3-trixie-slim

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS bridge
ARG TARGETOS TARGETARCH
# node:slim has no CA bundle for Go; copied into the final image.
RUN apk add --no-cache ca-certificates
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
# VERSION changes every commit and is visible to every later RUN, so it is
# declared last. The Go build cache stays in a cache mount, out of the layer
# that CI exports to its layer cache.
ARG VERSION=dev
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/waagent ./cmd/waagent \
 && mkdir -p /out/data

FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS dsh
ARG TARGETARCH
WORKDIR /opt/dsh
COPY dsh/package.json dsh/package-lock.json ./
# Native modules come prebuilt per platform, so no install scripts run.
# The Office and speech packages serve only dsh's web and voice apps. For
# the sed see dsh/dsh.sh; grep fails the build if dsh changes that line.
RUN case "$TARGETARCH" in \
      amd64) cpu=x64 ;; \
      arm64) cpu=arm64 ;; \
      *) echo "unsupported $TARGETARCH"; exit 1 ;; \
    esac \
 && npm ci --os=linux --cpu="$cpu" --libc=glibc \
      --ignore-scripts --no-audit --no-fund \
 && rm -rf node_modules/@deepseek-ai/libreoffice-kit-* \
      node_modules/sherpa-onnx-* \
 && boot=node_modules/@deepseek-ai/dsh-app-boot/lib \
 && old='createRequire(import.meta.url)("node-addon-require-builtin")' \
 && new='{ requireBuiltin: createRequire(import.meta.url) }' \
 && for f in "$boot/index.js" \
      "$boot/worker/profile-resolution-bootstrap.js"; do \
      grep -qF "$old" "$f" && sed -i "s|$old|$new|" "$f" || exit 1; \
    done \
 && npm cache clean --force

FROM ${NODE_IMAGE}
ARG VERSION=dev
LABEL org.opencontainers.image.title="wa-agent" \
  org.opencontainers.image.description="WhatsApp bridge with a dsh manager" \
  org.opencontainers.image.version="${VERSION}" \
  org.opencontainers.image.licenses="LGPL-3.0-or-later"
COPY COPYING COPYING.LESSER /usr/share/doc/waagent/
COPY --from=dsh /opt/dsh /opt/dsh
COPY --chmod=0755 dsh/dsh.sh /usr/local/bin/dsh
COPY dsh/manager.patch.yml /opt/waagent/manager.patch.yml
COPY --from=bridge /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=bridge /out/waagent /usr/local/bin/waagent
COPY --from=bridge --chown=1000:1000 /out/data /data
# uid 1000 is the image's node user; all state lives in /data.
USER 1000:1000
ENV HOME=/data \
    WA_STATE=/data/state.json \
    DSH_HOME=/data/dsh \
    DSH_TELEMETRY_DISABLED=1 \
    AGENT_CWD=/data/workspace \
    AGENT_CMD="dsh --profile acp --patch /opt/waagent/manager.patch.yml" \
    AGENT_ENV="DEEPSEEK_API_KEY DSH_HOME DSH_TELEMETRY_DISABLED"
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/waagent"]
