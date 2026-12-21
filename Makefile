# Upkeep developer commands. Every target runs on Linux (WSL2 is fine).
.DEFAULT_GOAL := build

# Static binaries, so one build runs on every distribution.
export CGO_ENABLED ?= 0
GO          ?= go
STATICCHECK ?= $(shell command -v staticcheck 2>/dev/null || ls $(HOME)/go/bin/staticcheck 2>/dev/null)
DOCS_PORT   ?= 8088
# The version that the programs report: the commit, and -dirty when the tree has changes, so that whoever installs a
# build can check which it is. A release sets it: make build VERSION=0.1.0, or make packages PACKAGE_VERSION=0.1.0.
VERSION     ?= $(or $(PACKAGE_VERSION),$(shell bash tools/version.sh))
GO_FILES     = $(shell find . -name '*.go' -not -path './.cache/*')

.PHONY: build packages test vet fmt-check lint check systemd-test packages-test trial alerts-test docs proto

build:
	$(GO) build -trimpath -ldflags "-X github.com/kabsdk/upkeep/internal/version.Version=$(VERSION)" -o bin/ ./cmd/...

# The .rpm and .deb packages, in bin/packages. A release: make packages PACKAGE_VERSION=0.1.0
packages: build
	bash tools/packages.sh

vet:
	$(GO) vet ./...

test: vet
	$(GO) test ./...

fmt-check:
	@out=$$(gofmt -l $(GO_FILES) </dev/null); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# staticcheck if it is installed: go install honnef.co/go/tools/cmd/staticcheck@2026.2.2
lint:
	@if [ -n "$(STATICCHECK)" ]; then $(STATICCHECK) ./...; else echo "staticcheck is not installed: skipped"; fi

# The Go code of the protocol, from proto/, with a pinned protoc. Only after a change to a .proto file.
proto:
	bash tools/proto.sh

# Everything a pull request must pass.
check: fmt-check test lint

# The command runner against a real systemd, in a container: AlmaLinux 9 (systemd 252) and 10 (257), Ubuntu 24.04 (255)
# and Debian 13 (257). One distribution: bash test/systemd/run.sh debian:13
systemd-test: build
	bash test/systemd/run.sh
	bash test/systemd/run.sh almalinux:10
	bash test/systemd/run.sh ubuntu:24.04
	bash test/systemd/run.sh debian:13

# The packages, installed, upgraded and removed in a container with systemd: AlmaLinux 9 and 10, Ubuntu 24.04 and
# Debian 13.
packages-test:
	bash test/packages/run.sh
	bash test/packages/run.sh almalinux:10
	bash test/packages/run.sh ubuntu:24.04
	bash test/packages/run.sh debian:13

# The container trial: the server and a group of three, in containers with systemd, installed from the packages. Its members
# are killed, restored from older copies of their disks and cut off, each case once and then at random for TRIAL_MINUTES
# (15), and no two may go down at once. About 35 minutes. TRIAL_SEED draws the same numbers again.
trial: packages
	bash test/trial/run.sh

# The alerts in monitoring/alerts.yml, with promtool in a container: the agent's metrics as node_exporter reads them,
# and each alert fires when it should and not before.
alerts-test:
	bash test/monitoring/run.sh

# The documentation site, on loopback only.
docs:
	@echo "Upkeep documentation: http://127.0.0.1:$(DOCS_PORT)/   the UI demo: http://127.0.0.1:$(DOCS_PORT)/demo/"
	python3 -m http.server --bind 127.0.0.1 --directory website $(DOCS_PORT)
