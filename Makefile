# SPDX-License-Identifier: LGPL-3.0-or-later
IMAGE    ?= waagent
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
PLATFORMS ?= linux/amd64,linux/arm64
ARCH     ?= $(shell go env GOARCH)
CA_BUNDLE ?= $(firstword $(wildcard /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem))
LDFLAGS  := -s -w -X main.version=$(VERSION)

.PHONY: test build image image-multiarch image-agent image-agent-multiarch oci image-prebuilt oci-prebuilt ko clean

test:
	go vet ./... && go test -race ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o build/waagent ./cmd/waagent

# One command: build the image in Docker (multi-stage, pulls golang:alpine).
image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE):$(VERSION) -t $(IMAGE):latest .

# Multi-arch image pushed to a registry: make image-multiarch IMAGE=ghcr.io/you/waagent
image-multiarch:
	docker buildx build --platform $(PLATFORMS) --build-arg VERSION=$(VERSION) \
		-t $(IMAGE):$(VERSION) --push .

# waagent + dsh manager (Dockerfile.agent), local and multi-arch.
image-agent:
	docker build -f Dockerfile.agent --build-arg VERSION=$(VERSION) -t $(IMAGE)-agent:$(VERSION) -t $(IMAGE)-agent:latest .

image-agent-multiarch:
	docker buildx build -f Dockerfile.agent --platform $(PLATFORMS) --build-arg VERSION=$(VERSION) \
		-t $(IMAGE)-agent:$(VERSION) --push .

# OCI image layout tarball (load with skopeo/crane/podman, or push anywhere).
oci:
	docker buildx build --build-arg VERSION=$(VERSION) \
		--output type=oci,dest=build/$(IMAGE)-$(VERSION).oci.tar .

# Offline path: compile on the host, package on scratch. Pulls nothing.
build/waagent-linux-$(ARCH):
	mkdir -p build/data
	cp $(CA_BUNDLE) build/ca-certificates.crt
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go build -trimpath -ldflags "$(LDFLAGS)" -o $@ ./cmd/waagent

image-prebuilt: build/waagent-linux-$(ARCH)
	docker build -f Dockerfile.prebuilt --build-arg TARGETARCH=$(ARCH) --build-arg VERSION=$(VERSION) \
		-t $(IMAGE):$(VERSION) -t $(IMAGE):latest .

oci-prebuilt: build/waagent-linux-$(ARCH)
	docker buildx build -f Dockerfile.prebuilt --build-arg TARGETARCH=$(ARCH) --build-arg VERSION=$(VERSION) \
		--output type=oci,dest=build/$(IMAGE)-$(VERSION).oci.tar .

# No Docker at all: https://ko.build  (KO_DOCKER_REPO=ghcr.io/you make ko)
ko:
	ko build --bare --platform=$(PLATFORMS) --tags $(VERSION) ./cmd/waagent

clean:
	rm -rf build
