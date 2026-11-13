# SPDX-License-Identifier: LGPL-3.0-or-later
IMAGE     ?= waagent-agent
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null \
               || echo dev)
PLATFORMS ?= linux/amd64,linux/arm64
LDFLAGS   := -s -w -X main.version=$(VERSION)

.PHONY: test build image image-multiarch oci clean

test:
	go vet ./... && go test -race ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" \
		-o build/waagent ./cmd/waagent

image:
	docker build --build-arg VERSION=$(VERSION) \
		-t $(IMAGE):$(VERSION) -t $(IMAGE):latest .

# Push both arches: make image-multiarch IMAGE=ghcr.io/you/waagent-agent
image-multiarch:
	docker buildx build --platform $(PLATFORMS) \
		--build-arg VERSION=$(VERSION) -t $(IMAGE):$(VERSION) --push .

# OCI layout tarball, for skopeo/crane/podman or copying to a host.
oci:
	docker buildx build --build-arg VERSION=$(VERSION) \
		--output type=oci,dest=build/$(IMAGE)-$(VERSION).oci.tar .

clean:
	rm -rf build
