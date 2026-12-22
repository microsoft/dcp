.DEFAULT_GOAL := help

ifneq (3.81,$(firstword $(sort $(MAKE_VERSION) 3.81)))
	$(error This Makefile requires make version 3.81 or newer. You have make version $(MAKE_VERSION))
endif

# Detect the operating system, and configure shell and shell commands.
ifeq ($(OS),Windows_NT)
	detected_OS := windows
	detected_arch := amd64
	SHELL := pwsh.exe
	.SHELLFLAGS := -Command
	repo_dir := $(shell Get-Location | Select-Object -ExpandProperty Path)
	mkdir := New-Item -ItemType Directory -Force -Path
	copy := Copy-Item -Force -Path
	rm_rf := Remove-Item -Recurse -Force -Path
	rm_f := Remove-Item -Force -Path
	home_dir := $(USERPROFILE)
	install := Copy-Item
	exe_suffix := .exe
	BUILD_TIMESTAMP ?= $(shell Get-Date -UFormat %FT%TZ -AsUTC)
	CLEAR_GOARGS := $$env:GOOS=""; $$env:GOARCH="";
else
	# -o pipefail will treat a pipeline as failed if one of the elements fail.
	SHELL := /usr/bin/env bash -o pipefail
	detected_OS := $(shell uname -s | awk '{print tolower($$0)}')
	detected_arch := $(shell uname -m)
	repo_dir := $(shell pwd)
	mkdir := mkdir -p -m 0755
	copy := cp -f
	rm_rf := rm -rf
	rm_f := rm -f
	home_dir := $(HOME)
	install := install -p
	exe_suffix :=
	BUILD_TIMESTAMP ?= $(shell date -u +%FT%TZ)
	CLEAR_GOARGS := GOOS="" GOARCH=""
endif

# Honor GOOS settings from the environment to determine appropriate suffix.
# This will allow us to honor the naming scheme of the target OS rather than
# always matching the behavior of the current host OS.
ifeq ($(GOOS),windows)
	bin_exe_suffix := .exe
else ifeq ($(GOOS).$(OS),.Windows_NT)
	bin_exe_suffix := .exe
else
	bin_exe_suffix :=
endif

ifeq ($(GOOS).$(detected_OS),.$(detected_OS))
	build_os := $(detected_OS)
else
	build_os := $(GOOS)
endif

ifeq ($(detected_arch),x86_64)
	PROTOC_ARCH := -x86_64
else ifeq ($(detected_arch),arm64)
	PROTOC_ARCH := -aarch_64
else ifeq ($(detected_arch),aarch64)
	PROTOC_ARCH := -aarch_64
endif

ifeq ($(detected_OS),windows)
	PROTOC_OS := win64
else ifeq ($(detected_OS),linux)
	PROTOC_OS := linux
else ifeq ($(detected_OS),darwin)
	PROTOC_OS := osx
else
	PROTOC_OS := $(detected_OS)
endif

PROTOC_ZIP = protoc-$(PROTOC_VERSION)-$(PROTOC_OS)$(PROTOC_ARCH).zip

ifeq ($(GOARCH).$(detected_arch),.x86_64)
	build_arch := amd64
	detected_arch := amd64
else ifeq ($(GOARCH).$(detected_arch),.$(detected_arch))
	build_arch := $(detected_arch)
else
	build_arch := $(GOARCH)
endif

ifeq ($(build_arch),amd64)
	GOVERSIONINFO_ARCH_FLAGS := -64
else ifeq ($(build_arch),arm64)
	GOVERSIONINFO_ARCH_FLAGS := -arm -64
else ifeq ($(build_arch),arm)
	GOVERSIONINFO_ARCH_FLAGS := -arm
else
	GOVERSIONINFO_ARCH_FLAGS :=
endif

## Environment variables affecting build and installation
# Note these have to be defined before they are used in targets

# Locations and names for binaries built from this repository
OUTPUT_BIN ?= $(repo_dir)/bin
DCP_DIR ?= $(home_dir)/.dcp
DCP_BINARY ?= ${OUTPUT_BIN}/dcp$(bin_exe_suffix)
DCPTUN_CLIENT_BINARY ?= $(OUTPUT_BIN)/dcptun_c

# Locations and definitions for tool binaries
GO_BIN ?= go
TOOL_BIN ?= $(repo_dir)/.toolbin
GOTOOL_BIN ?= $(GO_BIN) tool
CONTROLLER_GEN ?= $(GOTOOL_BIN) sigs.k8s.io/controller-tools/cmd/controller-gen
OPENAPI_GEN ?= $(GOTOOL_BIN) k8s.io/kube-openapi/cmd/openapi-gen
GOVERSIONINFO_GEN ?= $(GOTOOL_BIN) github.com/josephspurrier/goversioninfo/cmd/goversioninfo
GOLANGCI_LINT_TOOL ?= $(GOTOOL_BIN) -n github.com/golangci/golangci-lint/v2/cmd/golangci-lint
DELAY_TOOL ?= $(TOOL_BIN)/delay$(exe_suffix)
PROJECTDEBUG_TOOL ?= $(TOOL_BIN)/projectdebug$(exe_suffix)
LFWRITER_TOOL ?= $(TOOL_BIN)/lfwriter$(exe_suffix)
PARROT_TOOL ?= $(TOOL_BIN)/parrot$(exe_suffix)
PARROT_TOOL_CONTAINER_BINARY ?= $(TOOL_BIN)/parrot_c
CONTAINER_PROBE_TOOL_CONTAINER_BINARY ?= $(TOOL_BIN)/container_probe_c
TERMCHILD_TOOL ?= $(TOOL_BIN)/termchild$(exe_suffix)
SIGNAL_DISPOSITION_TOOL ?= $(TOOL_BIN)/signal-disposition$(exe_suffix)
GO_LICENSES ?= $(TOOL_BIN)/go-licenses$(exe_suffix)
PROTOC ?= $(TOOL_BIN)/protoc/bin/protoc$(exe_suffix)
GO_RUNTIME_OVERLAY_DIR ?= $(TOOL_BIN)/go-runtime-overlay
GO_RUNTIME_OVERLAY_FILE ?= $(GO_RUNTIME_OVERLAY_DIR)/overlay.json

ifeq ($(build_os),darwin)
	GO_RUNTIME_OVERLAY_ARG := -overlay="$(GO_RUNTIME_OVERLAY_FILE)"
	GO_RUNTIME_OVERLAY_PREREQ := $(GO_RUNTIME_OVERLAY_FILE)
else
	GO_RUNTIME_OVERLAY_ARG :=
	GO_RUNTIME_OVERLAY_PREREQ :=
endif

# Tool Versions
PROTOC_VERSION ?= 33.5
GO_LICENSES_VERSION ?= a8e910054a1e8bc3104cbe074fb7b2251b377a28

# DCP Version information
VERSION ?= dev
VERSION_MAJOR ?= 0
VERSION_MINOR ?= 0
VERSION_PATCH ?= 0
COMMIT ?= $(shell git rev-parse HEAD)

version_values := -X 'github.com/microsoft/dcp/internal/version.ProductVersion=$(VERSION)' -X 'github.com/microsoft/dcp/internal/version.CommitHash=$(COMMIT)' -X 'github.com/microsoft/dcp/internal/version.BuildTimestamp=$(BUILD_TIMESTAMP)'

# CGO_ENABLED has to be enabled (set to 1) for FIPS compliant builds
export CGO_ENABLED ?= 0

ifeq ($(detected_OS),windows)
	GO_SOURCES := $(shell Get-ChildItem -Include '*.go' -Exclude 'zz_generated*' -Recurse -File | Select-Object -ExpandProperty FullName)
	PROTO_SOURCES := $(shell Get-ChildItem -Path './internal/*' -Include '*.proto' -Recurse -File | Select-Object -ExpandProperty FullName | % { [System.IO.Path]::GetRelativePath("$(repo_dir)", $$_) } )
else
	GO_SOURCES := $(shell find . -name '*.go' -not -name 'zz_generated*' -type f)
	PROTO_SOURCES := $(shell find ./internal/*/proto -name '*.proto' -type f 2>/dev/null)
endif

PROTO_DEFINITIONS := $(PROTO_SOURCES:.proto=.pb.go)
PROTO_INTERFACES := $(PROTO_SOURCES:.proto=_grpc.pb.go)


##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk commands is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)


##@ Code generation

.PHONY: generate-go-runtime-overlay
generate-go-runtime-overlay: $(GO_RUNTIME_OVERLAY_PREREQ) ## Generate the Darwin Go runtime overlay used by DCP builds

.PHONY: generate
generate: generate-object-methods generate-openapi generate-goversioninfo generate-grpc ## Generate artifacts needed for DCP binary build: object copy methods, OpenAPI definitions, binary version info, and gRPC files.

.PHONY: generate-ci
generate-ci: generate generate-licenses ## Generate all codegen artifacts including licenses/notice files.

.PHONY: generate-object-methods
generate-object-methods: ## Generates object copy methods for resources defined in this repo
	$(CLEAR_GOARGS) $(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="github.com/microsoft/dcp/api/..." paths="github.com/microsoft/dcp/pkg/commonapi/..."

define run-openapi-gen
$(CLEAR_GOARGS) $(OPENAPI_GEN) \
	--output-pkg pkg/generated/openapi \
	--output-file pkg/generated/openapi/zz_generated.openapi.go \
	--go-header-file $(repo_dir)/hack/boilerplate.go.txt \
	--output-dir "$(repo_dir)" \
	--output-model-name-file zz_generated.model_name.go \
	--readonly-pkg k8s.io/apimachinery/pkg/apis/meta/v1 \
	--readonly-pkg k8s.io/apimachinery/pkg/runtime \
	--readonly-pkg k8s.io/apimachinery/pkg/version \
	--report-filename - \
	$(OPENAPI_GEN_OPTS) \
	github.com/microsoft/dcp/api/v1 \
	github.com/microsoft/dcp/api/v2 \
	github.com/microsoft/dcp/pkg/commonapi \
	k8s.io/apimachinery/pkg/apis/meta/v1 k8s.io/apimachinery/pkg/runtime k8s.io/apimachinery/pkg/version
endef

.PHONY: generate-openapi
generate-openapi: ## Generates OpenAPI definitions for resources defined in this repo
	$(run-openapi-gen)

.PHONY: generate-openapi-debug
generate-openapi-debug: OPENAPI_GEN_OPTS = -v 6
generate-openapi-debug: ## Runs OpenAPI generator with additional options for debugging
	$(run-openapi-gen)

.PHONY: generate-goversioninfo
generate-goversioninfo:
ifeq ($(build_os),windows)
	$(CLEAR_GOARGS) $(GOVERSIONINFO_GEN) $(GOVERSIONINFO_ARCH_FLAGS) -o $(repo_dir)/cmd/dcp/resource.syso -file-version "$(VERSION)" -product-version "$(VERSION) $(COMMIT)" -ver-major=$(VERSION_MAJOR) -ver-minor=$(VERSION_MINOR) -ver-patch=$(VERSION_PATCH) -ver-build=0 $(repo_dir)/cmd/win_version_info.json ## Generates version information for Windows binaries
else
	-$(rm_f) $(repo_dir)/cmd/dcp/resource.syso
endif

.PHONY: generate-grpc
generate-grpc: generate-grpc-proto generate-grpc-interfaces ## Generates Go code for communication via gRPC protocol

.PHONY: generate-grpc-proto
generate-grpc-proto: $(PROTO_DEFINITIONS)
generate-grpc-proto: grpc_plugin_url = google.golang.org/protobuf/cmd/protoc-gen-go
generate-grpc-proto: grpc_plugin_name = protoc-gen-go
generate-grpc-proto: protoc_args = --go_out=. --go_opt=paths=source_relative
generate-grpc-proto: grpc_plugin_path = $(shell $(CLEAR_GOARGS) $(GOTOOL_BIN) -n $(grpc_plugin_url))
$(PROTO_DEFINITIONS): %.pb.go: %.proto | $(PROTOC)
	$(PROTOC) $(protoc_args) "--plugin=$(grpc_plugin_name)=$(grpc_plugin_path)" $<

.PHONY: generate-grpc-interfaces
generate-grpc-interfaces: $(PROTO_INTERFACES)
generate-grpc-interfaces: grpc_plugin_url = google.golang.org/grpc/cmd/protoc-gen-go-grpc
generate-grpc-interfaces: grpc_plugin_name = protoc-gen-go-grpc
generate-grpc-interfaces: protoc_args = --go-grpc_out=. --go-grpc_opt=paths=source_relative
generate-grpc-interfaces: grpc_plugin_path = $(shell $(CLEAR_GOARGS) $(GOTOOL_BIN) -n $(grpc_plugin_url))
$(PROTO_INTERFACES): %_grpc.pb.go: %.proto | $(PROTOC)
	$(PROTOC) $(protoc_args) "--plugin=$(grpc_plugin_name)=$(grpc_plugin_path)" $<

.PHONY: generate-licenses
generate-licenses: generate-dependency-notices ## Generates license/notice files for all dependencies

# # We ignore the standard library (go list std) as a workaround for https://github.com/google/go-licenses/issues/244.
# The awk script converts the output of `go list std` (line separated modules) to the input that `--ignore` expects
GO_LICENSES_STD_IGNORE := $(shell go list std | awk 'NR > 1 { printf(",") } { printf("%s",$$0) } END { print "" }'),internal/syscall/windows,internal/syscall/windows/registry,internal/syscall/windows/sysdll
.PHONY: generate-dependency-notices
generate-dependency-notices: go-licenses
ifeq ($(detected_OS),windows)
	$$env:GOOS="windows"; $(GO_LICENSES) report ./cmd/dcp --template NOTICE.tmpl --ignore github.com/microsoft/dcp --ignore $(GO_LICENSES_STD_IGNORE) > NOTICE.windows
	$$env:GOOS="darwin"; $(GO_LICENSES) report ./cmd/dcp --template NOTICE.tmpl --ignore github.com/microsoft/dcp --ignore $(GO_LICENSES_STD_IGNORE) > NOTICE.darwin
	$$env:GOOS="linux"; $(GO_LICENSES) report ./cmd/dcp --template NOTICE.tmpl --ignore github.com/microsoft/dcp --ignore $(GO_LICENSES_STD_IGNORE) > NOTICE.linux
	$(CLEAR_GOARGS) $(GO_BIN) run scripts/notice.go
else
	GOOS="windows" $(GO_LICENSES) report ./cmd/dcp --template NOTICE.tmpl --ignore github.com/microsoft/dcp --ignore $(GO_LICENSES_STD_IGNORE) > NOTICE.windows
	GOOS="darwin" $(GO_LICENSES) report ./cmd/dcp --template NOTICE.tmpl --ignore github.com/microsoft/dcp --ignore $(GO_LICENSES_STD_IGNORE) > NOTICE.darwin
	GOOS="linux" $(GO_LICENSES) report ./cmd/dcp --template NOTICE.tmpl --ignore github.com/microsoft/dcp --ignore $(GO_LICENSES_STD_IGNORE) > NOTICE.linux
	$(CLEAR_GOARGS) $(GO_BIN) run scripts/notice.go
endif

.PHONY: go-licenses
go-licenses: $(GO_LICENSES)
$(GO_LICENSES): | $(TOOL_BIN)
ifeq ($(detected_OS),windows)
	if (-not (Test-Path "$(GO_LICENSES)")) { $$env:GOBIN = "$(TOOL_BIN)"; $(CLEAR_GOARGS) $(GO_BIN) install github.com/danegsta/go-licenses/v2@$(GO_LICENSES_VERSION); $$env:GOBIN = $$null; }
else
	[[ -s $(GO_LICENSES) ]] || GOBIN=$(TOOL_BIN) $(CLEAR_GOARGS) $(GO_BIN) install github.com/danegsta/go-licenses/v2@$(GO_LICENSES_VERSION)
endif


##@ Development

ifeq ($(build_os),linux)
COMMON_BUILD_PREREQS := build-dcp build-dcptun-containerexe
COMPILE_PREREQS := $(COMMON_BUILD_PREREQS)
else
COMMON_BUILD_PREREQS := build-dcp
COMPILE_PREREQS := $(COMMON_BUILD_PREREQS) build-dcptun-containerexe
endif

# Note: Go runtime is incompatible with C/C++ stack protection feature https://github.com/golang/go/blob/master/src/runtime/cgo/cgo.go#L28 More info/rationale https://github.com/golang/go/issues/21871#issuecomment-329330371
release: BUILD_ARGS := $(BUILD_ARGS) -buildmode=pie -ldflags "-bindnow -s -w $(version_values)"
release: $(COMMON_BUILD_PREREQS) ## Builds all binaries with flags to reduce binary size

compile: BUILD_ARGS := $(BUILD_ARGS) -ldflags "$(version_values)"
compile: $(COMPILE_PREREQS) ## Builds all binaries (skips codegen)

compile-debug: BUILD_ARGS := $(BUILD_ARGS) -gcflags="all=-N -l" -ldflags "$(version_values)"
ifeq ($(detected_OS),linux)
compile-debug: BUILD_ARGS := $(BUILD_ARGS) -race
compile-debug: CGO_ENABLED := 1
endif
compile-debug: $(COMPILE_PREREQS) ## Builds all binaries with debug symbols (good for debugging; skips codegen; enables automatic race detection if possible)

build: generate compile ## Runs codegen and builds all DCP binaries

build-ci: generate-ci release ## Runs codegen, including license/notice files, then builds all DCP binaries with flags to reduce binary size

.PHONY: build-dcp
build-dcp: $(DCP_BINARY) ## Builds DCP CLI binary
$(DCP_BINARY): $(GO_SOURCES) go.mod $(GO_RUNTIME_OVERLAY_PREREQ) | ${OUTPUT_BIN}
	$(GO_BIN) build -o $(DCP_BINARY) $(GO_RUNTIME_OVERLAY_ARG) $(BUILD_ARGS) ./cmd/dcp

.PHONY: build-dcptun-containerexe
build-dcptun-containerexe: $(DCPTUN_CLIENT_BINARY) ## Builds DCP reverse network tunnel client binary for Linux (to be used in containers)
$(DCPTUN_CLIENT_BINARY): $(GO_SOURCES) go.mod | $(OUTPUT_BIN)
ifeq ($(detected_OS),windows)
	$$env:GOOS = "linux"; $(GO_BIN) build -o $(DCPTUN_CLIENT_BINARY) $(BUILD_ARGS) ./cmd/dcptun
else
	GOOS=linux $(GO_BIN) build -o $(DCPTUN_CLIENT_BINARY) $(BUILD_ARGS) ./cmd/dcptun
endif

.PHONY: clean
clean: | ${OUTPUT_BIN} ${TOOL_BIN} ## Deletes build output (all binaries), and all cached tool binaries.
	$(rm_rf) $(OUTPUT_BIN)/*
	$(rm_rf) $(TOOL_BIN)/*

.PHONY: lint
lint: GOLANGCI_LINT := $(shell $(CLEAR_GOARGS) $(GOLANGCI_LINT_TOOL))
lint: generate-grpc ## Runs the linter
ifeq ($(detected_OS),windows)
	$$env:GOOS="windows"; $(GOLANGCI_LINT) run --timeout 10m
	$$env:GOOS="darwin"; $(GOLANGCI_LINT) run --timeout 10m
	$$env:GOOS="linux"; $(GOLANGCI_LINT) run --timeout 10m
else
	GOOS="windows" $(GOLANGCI_LINT) run --timeout 10m
	GOOS="darwin" $(GOLANGCI_LINT) run --timeout 10m
	GOOS="linux" $(GOLANGCI_LINT) run --timeout 10m
endif

.PHONY: install
install: compile | $(DCP_DIR) ## Installs all binaries to their destinations
	$(install) $(DCP_BINARY) $(DCP_DIR)
	$(install) $(DCPTUN_CLIENT_BINARY) $(DCP_DIR)

.PHONY: uninstall
uninstall: ## Uninstalls all binaries from their destinations
	$(rm_f) $(DCP_DIR)/dcp$(bin_exe_suffix)
	$(rm_f) $(DCP_DIR)/dcptun_c

ifneq ($(detected_OS),windows)
.PHONY: link-dcp
link-dcp: ## Links the dcp binary to /usr/local/bin (macOS/Linux ONLY). Use 'sudo -E" to run this target (sudo -E make link-dcp). Typically it is a one-time operation (the symbolic link does not need to change when you modify the binary).
	ln -s -v $(DCP_DIR)/dcp$(bin_exe_suffix) /usr/local/bin/dcp$(bin_exe_suffix)
endif

##@ Test targets

# NOTE: The Windows github and CI pipelines run Windows tests via scripts/test-ci.ps1
# instead of invoking `make test-ci`, so the Windows agent does not need to acquire
# GNU make. Keep scripts/test-ci.ps1 in sync with the TEST_PREREQS list below and
# with the `test-ci` / `test-ci-prereqs` targets: any change to the set of
# prerequisites, the build flags, or the final `go test` invocation must be
# mirrored there.

ifeq (4.4,$(firstword $(sort $(MAKE_VERSION) 4.4)))
TEST_PREREQS := generate-grpc .WAIT build-dcp build-dcptun-containerexe cache-delve container-probe-tool-containerexe delay-tool lfwriter-tool parrot-tool parrot-tool-containerexe projectdebug-tool termchild-tool
else
TEST_PREREQS := generate-grpc build-dcp build-dcptun-containerexe cache-delve container-probe-tool-containerexe delay-tool lfwriter-tool parrot-tool parrot-tool-containerexe projectdebug-tool termchild-tool
endif
ifeq ($(build_os),darwin)
TEST_PREREQS := $(TEST_PREREQS) signal-disposition-tool
endif

.PHONY: test-prereqs
test-prereqs: BUILD_ARGS := $(BUILD_ARGS) -gcflags="all=-N -l" -ldflags "$(version_values)"
test-prereqs: $(TEST_PREREQS) ## Ensures all prerequisites for running tests are built (run this before running tests selectively)

# NOTE: Keep scripts/test-ci.ps1 in sync with test-ci-prereqs (see comment above TEST_PREREQS).
.PHONY: test-ci-prereqs
test-ci-prereqs: $(TEST_PREREQS)

COMMON_TEST_OPTS := -coverprofile cover.out -count 1 -timeout 20m
ifeq ($(CGO_ENABLED),0)
TEST_OPTS := $(COMMON_TEST_OPTS)
else
TEST_OPTS := $(COMMON_TEST_OPTS) -race
endif

.PHONY: test
test: test-prereqs $(GO_RUNTIME_OVERLAY_PREREQ) ## Run all tests in the repository
	$(GO_BIN) test ./... $(GO_RUNTIME_OVERLAY_ARG) $(TEST_OPTS) -parallel 32

# NOTE: Keep scripts/test-ci.ps1 in sync with test-ci (see comment above TEST_PREREQS).
.PHONY: test-ci
test-ci: test-ci-prereqs $(GO_RUNTIME_OVERLAY_PREREQ) ## Runs tests in a way appropriate for CI pipeline, with linting etc.
	$(GO_BIN) test ./... $(GO_RUNTIME_OVERLAY_ARG) $(TEST_OPTS)

## Development and test support targets

${OUTPUT_BIN}:
	$(mkdir) ${OUTPUT_BIN}

${OUTPUT_BIN}/ext/bin/: | ${OUTPUT_BIN}
	$(mkdir) ${OUTPUT_BIN}/ext/
	$(mkdir) ${OUTPUT_BIN}/ext/bin/

$(TOOL_BIN):
	$(mkdir) $(TOOL_BIN)

ifeq ($(build_os),darwin)
.PHONY: force-go-runtime-overlay
force-go-runtime-overlay:
# Apply the upstream fix for golang/go#81009 to the selected toolchain without
# replacing unrelated standard-library source.
$(GO_RUNTIME_OVERLAY_FILE): force-go-runtime-overlay $(wildcard ./internal/tools/goruntimeoverlay/*) | $(TOOL_BIN)
	$(CLEAR_GOARGS) $(GO_BIN) run ./internal/tools/goruntimeoverlay --output-dir "$(GO_RUNTIME_OVERLAY_DIR)"
endif

$(DCP_DIR):
	$(mkdir) $(DCP_DIR)

.PHONY: protoc
protoc: $(PROTOC)
ifeq ($(detected_OS),windows)
$(PROTOC): | $(TOOL_BIN)
	@if (-not (Test-Path "$(PROTOC)")) { curl -sSfL --output-dir "$(TOOL_BIN)" --output "$(PROTOC_ZIP)" https://github.com/protocolbuffers/protobuf/releases/download/v$(PROTOC_VERSION)/$(PROTOC_ZIP) && Expand-Archive -Path "$(TOOL_BIN)/$(PROTOC_ZIP)" -DestinationPath "$(TOOL_BIN)/protoc" -Force }
else
$(PROTOC): | $(TOOL_BIN)
	@[[ -s $(PROTOC) ]] || \
	{ \
		curl -sSfL --output '$(TOOL_BIN)/$(PROTOC_ZIP)' https://github.com/protocolbuffers/protobuf/releases/download/v$(PROTOC_VERSION)/$(PROTOC_ZIP) \
		&& unzip -q -o -DD '$(TOOL_BIN)/$(PROTOC_ZIP)' -d '$(TOOL_BIN)/protoc'; \
	}
endif

.PHONY: cache-delve
cache-delve: ## Acquires the host Delve Go tool registered in go.mod without starting a debug session
ifeq ($(detected_OS),windows)
	$$env:CGO_ENABLED = "0"; $(CLEAR_GOARGS) $(GOTOOL_BIN) -n github.com/go-delve/delve/cmd/dlv
else
	CGO_ENABLED=0 $(CLEAR_GOARGS) $(GOTOOL_BIN) -n github.com/go-delve/delve/cmd/dlv
endif

.PHONY: projectdebug-tool
projectdebug-tool: $(PROJECTDEBUG_TOOL) ## Builds the Project debug target with optimizations and inlining disabled
$(PROJECTDEBUG_TOOL): $(wildcard ./test/projectdebug/*.go) $(GO_RUNTIME_OVERLAY_PREREQ) Makefile | $(TOOL_BIN)
	$(GO_BIN) build -o $(PROJECTDEBUG_TOOL) $(GO_RUNTIME_OVERLAY_ARG) -gcflags="all=-N -l" github.com/microsoft/dcp/test/projectdebug

# delay-tool is used for process package testing
.PHONY: delay-tool
delay-tool: $(DELAY_TOOL)
$(DELAY_TOOL): $(wildcard ./test/delay/*.go) $(GO_RUNTIME_OVERLAY_PREREQ) | $(TOOL_BIN)
	$(GO_BIN) build -o $(DELAY_TOOL) $(GO_RUNTIME_OVERLAY_ARG) github.com/microsoft/dcp/test/delay

# termchild-tool is used for internal/termpty pseudo-terminal tests
.PHONY: termchild-tool
termchild-tool: $(TERMCHILD_TOOL)
$(TERMCHILD_TOOL): $(wildcard ./test/termchild/*.go) $(GO_RUNTIME_OVERLAY_PREREQ) | $(TOOL_BIN)
	$(GO_BIN) build -o $(TERMCHILD_TOOL) $(GO_RUNTIME_OVERLAY_ARG) github.com/microsoft/dcp/test/termchild

# signal-disposition captures the signal state inherited by an exec'd child before
# its Go runtime initializes.
ifeq ($(build_os),darwin)
.PHONY: signal-disposition-tool
signal-disposition-tool: $(SIGNAL_DISPOSITION_TOOL)
$(SIGNAL_DISPOSITION_TOOL): $(wildcard ./test/signaldisposition/*.go) $(GO_RUNTIME_OVERLAY_PREREQ) | $(TOOL_BIN)
	CGO_ENABLED=1 $(GO_BIN) build -o $(SIGNAL_DISPOSITION_TOOL) $(GO_RUNTIME_OVERLAY_ARG) github.com/microsoft/dcp/test/signaldisposition
endif

# lfwriter tool is used for testing lockfile package
.PHONY: lfwriter-tool
lfwriter-tool: $(LFWRITER_TOOL)
$(LFWRITER_TOOL): $(wildcard ./test/lfwriter/*.go) $(GO_RUNTIME_OVERLAY_PREREQ) | $(TOOL_BIN)
	$(GO_BIN) build -o $(LFWRITER_TOOL) $(GO_RUNTIME_OVERLAY_ARG) github.com/microsoft/dcp/test/lfwriter

# parrot tool is used for testing network connectivity
.PHONY: parrot-tool
parrot-tool: $(PARROT_TOOL)
$(PARROT_TOOL): $(wildcard ./test/parrot/*.go) $(GO_RUNTIME_OVERLAY_PREREQ) | $(TOOL_BIN)
	$(GO_BIN) build -o $(PARROT_TOOL) $(GO_RUNTIME_OVERLAY_ARG) github.com/microsoft/dcp/test/parrot

# Builds a static parrot binary suitable for the scratch-based test container image.
.PHONY: parrot-tool-containerexe
parrot-tool-containerexe: $(PARROT_TOOL_CONTAINER_BINARY)
$(PARROT_TOOL_CONTAINER_BINARY): Makefile $(wildcard ./test/parrot/*.go) | $(TOOL_BIN)
ifeq ($(detected_OS),windows)
	$$env:CGO_ENABLED = "0"; $$env:GOOS = "linux"; $(GO_BIN) build -o $(PARROT_TOOL_CONTAINER_BINARY) github.com/microsoft/dcp/test/parrot
else
	CGO_ENABLED=0 GOOS=linux $(GO_BIN) build -o $(PARROT_TOOL_CONTAINER_BINARY) github.com/microsoft/dcp/test/parrot
endif

# Builds a static probe binary for the scratch-based container conformance image.
.PHONY: container-probe-tool-containerexe
container-probe-tool-containerexe: $(CONTAINER_PROBE_TOOL_CONTAINER_BINARY)
$(CONTAINER_PROBE_TOOL_CONTAINER_BINARY): Makefile $(wildcard ./test/containerprobe/*.go) | $(TOOL_BIN)
ifeq ($(detected_OS),windows)
	$$env:CGO_ENABLED = "0"; $$env:GOOS = "linux"; $(GO_BIN) build -o $(CONTAINER_PROBE_TOOL_CONTAINER_BINARY) github.com/microsoft/dcp/test/containerprobe
else
	CGO_ENABLED=0 GOOS=linux $(GO_BIN) build -o $(CONTAINER_PROBE_TOOL_CONTAINER_BINARY) github.com/microsoft/dcp/test/containerprobe
endif

.PHONY: httpcontent-stream-repro
httpcontent-stream-repro:
	dotnet build test/HttpContentStreamRepro.Server/HttpContentStreamRepro.Server.csproj
