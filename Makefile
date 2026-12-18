# Upkeep developer commands. Every target runs on Linux (WSL2 is fine).
.DEFAULT_GOAL := build

# Static binaries, so one build runs on every distribution.
export CGO_ENABLED ?= 0
GO          ?= go
STATICCHECK ?= $(shell command -v staticcheck 2>/dev/null || ls $(HOME)/go/bin/staticcheck 2>/dev/null)
DOCS_PORT   ?= 8088
# The version that the programs report: the commit, and -dirty when the tree has changes, so that whoever installs a
# build can check which it is. A release sets it: make build VERSION=0.1.0.
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GO_FILES     = $(shell find . -name '*.go' -not -path './.cache/*' -not -path './ansible/.ansible/*')

.PHONY: build test vet fmt-check lint ansible-lint check ansible-test systemd-test trial alerts-test docs proto

build:
	$(GO) build -trimpath -ldflags "-X github.com/kabsdk/upkeep/internal/version.Version=$(VERSION)" -o bin/ ./cmd/...

vet:
	$(GO) vet ./...

test: vet
	$(GO) test ./...

fmt-check:
	@out=$$(gofmt -l $(GO_FILES) </dev/null); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# staticcheck if it is installed: go install honnef.co/go/tools/cmd/staticcheck@2026.2.2
lint:
	@if [ -n "$(STATICCHECK)" ]; then $(STATICCHECK) ./...; else echo "staticcheck is not installed: skipped"; fi
ansible-lint:
	@if [ -d ansible ]; then cd ansible && ansible-lint --profile production; fi

# The Go code of the protocol, from proto/, with a pinned protoc. Only after a change to a .proto file.
proto:
	bash tools/proto.sh

# Everything a pull request must pass.
check: fmt-check test lint ansible-lint

# The Ansible role on containers with systemd, AlmaLinux 9 and Ubuntu 24.04: run twice, the second run changes
# nothing; a config the agent refuses is never installed. One distribution: bash test/ansible/run.sh debian:13. Then the
# server and two agents of one group, which take the lease one at a time.
ansible-test: build
	bash test/ansible/run.sh
	bash test/ansible/run.sh ubuntu:24.04
	bash test/ansible/group.sh

# The command runner against a real systemd, in a container: AlmaLinux 9 (systemd 252) and Ubuntu 24.04 (255). One
# distribution: bash test/systemd/run.sh debian:13
systemd-test: build
	bash test/systemd/run.sh
	bash test/systemd/run.sh ubuntu:24.04
	bash test/systemd/run.sh debian:13

# The container trial: the server and a group of three, in containers with systemd, installed by the play. Its members
# are killed, restored from older copies of their disks and cut off, each case once and then at random for TRIAL_MINUTES
# (15), and no two may go down at once. About 35 minutes. TRIAL_SEED draws the same numbers again.
trial: build
	bash test/trial/run.sh

# The alerts in monitoring/alerts.yml, with promtool in a container: the agent's metrics as node_exporter reads them,
# and each alert fires when it should and not before.
alerts-test:
	bash test/monitoring/run.sh

# The documentation site, on loopback only.
docs:
	@echo "Upkeep documentation: http://127.0.0.1:$(DOCS_PORT)/   the UI demo: http://127.0.0.1:$(DOCS_PORT)/demo/"
	python3 -m http.server --bind 127.0.0.1 --directory website $(DOCS_PORT)
