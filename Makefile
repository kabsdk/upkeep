# Upkeep developer commands. Every target runs on Linux (WSL2 is fine).
.DEFAULT_GOAL := build

# Static binaries, so one build runs on every distribution.
export CGO_ENABLED ?= 0
# The Go version that go.mod names, also where a newer one is installed: the one that make vulns has looked at. auto is for
# the tools that need a newer one for themselves, such as nfpm.
export GOTOOLCHAIN := go$(shell sed -n 's/^go //p' go.mod)+auto
# Only what is in the commit and in go.sum: no go.work, here or in a folder above, and no vendor folder takes a dependency's place.
export GOWORK := off
export GOFLAGS := -mod=readonly
GO          ?= go
DOCS_PORT   ?= 8088
# The version that the programs report: the commit, and -dirty when the tree has changes, so that whoever installs a
# build can check which it is. A release sets it: make build VERSION=0.1.0, or make packages PACKAGE_VERSION=0.1.0.
VERSION     ?= $(or $(PACKAGE_VERSION),$(shell bash tools/version.sh))
GO_FILES     = $(shell find . -name '*.go' -not -path './.cache/*')

.PHONY: build packages test vet fmt-check lint vulns check systemd-test packages-test trial alerts-test page-test ui-test demo pictures docs proto

build:
	$(GO) build -trimpath -buildvcs=false -ldflags "-X github.com/kabsdk/upkeep/internal/version.Version=$(VERSION)" -o bin/ ./cmd/...

# The .rpm and .deb packages, in bin/packages. A release: make packages PACKAGE_VERSION=0.1.0
packages: build
	bash tools/packages.sh

vet:
	$(GO) vet ./...

test: vet
	$(GO) test ./...

# With the gofmt of the Go that go.mod names: another version's can want something else.
fmt-check:
	@root=$$($(GO) env GOROOT) && out=$$("$${root:?}/bin/gofmt" -l $(GO_FILES) </dev/null) || exit 1; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# staticcheck, built with the Go that go.mod names: one that an older Go built cannot read this code. tools.mod names its version, so that
# go.mod has only what the programs need.
lint:
	$(GO) tool -modfile=tools.mod staticcheck ./...

# The Go code of the protocol, from proto/, with a pinned protoc. Only after a change to a .proto file.
proto:
	bash tools/proto.sh

# Known vulnerabilities that the code reaches, in Go's standard library and in what is linked in. It needs the network: it
# reads the list from vuln.go.dev, and asks there for the entries of the modules in go.mod, but sends no code. A hole in Go
# itself is fixed by naming a newer version in go.mod.
vulns:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

# Everything a pull request must pass.
check: fmt-check test lint vulns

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

# The alerts in monitoring/alerts.yml, with promtool in a container: the metrics as Prometheus gets them,
# and each alert fires when it should and not before.
alerts-test:
	bash test/monitoring/run.sh

# What the web interface's script shows when it does not know something, and whether the demo answers as the server does and its
# controls do what they say, with Node in a container.
page-test:
	docker run --rm --network none -v "$(CURDIR):/src:ro" $(or $(NODE_IMAGE),node:22-alpine) node --test --test-timeout=180000 /src/test/page/page_test.js /src/test/page/demo_test.js

# The web interface in a browser, on the demo: nothing is cut off, no page fails, and the links in LINKS lead where they should.
# Making the image needs the network, and 3.7 GB on the disk.
ui-test: demo
	docker build -t upkeep-ui-test - < test/page/ui.Dockerfile
	docker run --rm --init --network none --user "$(shell id -u):$(shell id -g)" -v "$(CURDIR)/website:/src/website:ro" -v "$(CURDIR)/test/page:/src/test/page:ro" upkeep-ui-test node --test --test-timeout=600000 /src/test/page/ui_test.js

# The demo, website/demo/, from the server's web interface. After every change of internal/server/page/.
demo:
	bash tools/demo.sh

# The README's pictures in docs/pictures/, from the guide's first page: run it after every change of a picture there.
pictures:
	bash tools/pictures.sh

# The documentation site, on loopback only.
docs:
	@echo "Upkeep documentation: http://127.0.0.1:$(DOCS_PORT)/   the demo: http://127.0.0.1:$(DOCS_PORT)/demo/"
	python3 -m http.server --bind 127.0.0.1 --directory website $(DOCS_PORT)
