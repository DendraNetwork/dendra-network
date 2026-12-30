BRANCH := $(shell git rev-parse --abbrev-ref HEAD)
COMMIT := $(shell git log -1 --format='%H')
APPNAME := dendra

# do not override user values
ifeq (,$(VERSION))
  VERSION := $(shell git describe --exact-match 2>/dev/null)
  # if VERSION is empty, then populate it with branch name and raw commit hash
  ifeq (,$(VERSION))
    VERSION := $(BRANCH)-$(COMMIT)
  endif
endif

# Update the ldflags with the app, client & server names
ldflags = -X github.com/cosmos/cosmos-sdk/version.Name=$(APPNAME) \
	-X github.com/cosmos/cosmos-sdk/version.AppName=$(APPNAME)d \
	-X github.com/cosmos/cosmos-sdk/version.Version=$(VERSION) \
	-X github.com/cosmos/cosmos-sdk/version.Commit=$(COMMIT)

BUILD_FLAGS := -ldflags '$(ldflags)'

##############
###  Test  ###
##############

test-unit:
	@echo Running unit tests...
	@go test -mod=readonly -v -timeout 30m ./...

test-race:
	@echo Running unit tests with race condition reporting...
	@go test -mod=readonly -v -race -timeout 30m ./...

test-cover:
	@echo Running unit tests and creating coverage report...
	@go test -mod=readonly -v -timeout 30m -coverprofile=$(COVER_FILE) -covermode=atomic ./...
	@go tool cover -html=$(COVER_FILE) -o $(COVER_HTML_FILE)
	@rm $(COVER_FILE)

bench:
	@echo Running unit tests with benchmarking...
	@go test -mod=readonly -v -timeout 30m -bench=. ./...

test: govet govulncheck test-unit

.PHONY: test test-unit test-race test-cover bench

#################
###  Install  ###
#################

all: install

install:
	@echo "--> ensure dependencies have not been modified"
	@go mod verify
	@echo "--> installing $(APPNAME)d"
	@go install $(BUILD_FLAGS) -mod=readonly ./cmd/$(APPNAME)d

.PHONY: all install

##################
###  Protobuf  ###
##################

# Generation goes through `buf`, which is pinned in the `tool` block of go.mod: `go tool` builds it
# from the module graph, so regenerating protobuf code needs a Go toolchain and nothing else. No
# project scaffolder has to be installed to touch a single `.pb.go`, and every generator version is
# pinned by the module graph.
#
# `buf.gen.gogo.yaml` sets `out: .`, so buf writes its output under `proto/<module path>/...` instead
# of in place. The files are moved onto the tree they belong to and the staging tree is removed. The
# module path is read from go.mod rather than written here, so a rename of the module does not leave
# a stale path behind in this file. Both targets refuse to start when that read returns nothing:
# PROTO_STAGE would then be `proto/` itself, and the first `rm -rf` would delete the sources.
GO_MODULE   := $(shell go list -m)
PROTO_STAGE := proto/$(GO_MODULE)

# The Go toolchain the generated code is produced and checked with: the one `toolchain` line of go.mod, read as
# .githooks/pre-commit reads it. Under the default GOTOOLCHAIN=auto that line is only a minimum, so a newer go on the
# machine would run instead and generate the code differently (go 1.27 gave false differences against the committed
# tree). Both targets run every go of their recipe under it, whatever GOTOOLCHAIN the caller set, and refuse when
# go.mod has no such line, more than one, or a value that is not a go version
# (dendra/onchain-staging/dendra_proto_toolchain_test.sh).
PROTO_GOTOOLCHAIN := $(shell awk '{ sub(/[[:cntrl:]]+$$/, "") } $$1 == "toolchain" && (NF == 2 || $$3 == "//") { print $$2 }' go.mod 2>/dev/null)
proto-gen proto-check: export GOTOOLCHAIN := $(PROTO_GOTOOLCHAIN)
PROTO_TOOLCHAIN_GUARD = printf '%s' "$(PROTO_GOTOOLCHAIN)" | grep -Eqx 'go[0-9][0-9A-Za-z.]*' || { echo "    go.mod must have exactly one toolchain line naming a go version (read: [$(PROTO_GOTOOLCHAIN)]): refusing to generate under another toolchain"; exit 1; }

proto-deps:
	@echo "--> Proto plugins are declared in the tool block of go.mod; run 'go tool' to list them"

proto-gen:
	@echo "--> Generating protobuf files (buf, $(PROTO_GOTOOLCHAIN))"
	@$(PROTO_TOOLCHAIN_GUARD)
	@test -n "$(GO_MODULE)" || { echo "    go list -m returned no module path (is go on PATH?): refusing to touch $(PROTO_STAGE)"; exit 1; }
	@rm -rf "$(PROTO_STAGE)"
	@cd proto && go tool github.com/bufbuild/buf/cmd/buf generate --template buf.gen.gogo.yaml
	@test -d "$(PROTO_STAGE)" || { echo "    buf produced nothing under $(PROTO_STAGE)"; exit 1; }
	@cp -R "$(PROTO_STAGE)/." .
	@rm -rf "$(PROTO_STAGE)"
	@find proto -type d -empty -delete
	@echo "--> Generated protobuf files moved into the module tree"

# Proof that the committed generated code is exactly what the pinned toolchain produces. Regenerates
# into a staging tree and compares byte for byte, leaving the working tree untouched. A drift between
# the `.proto` files and the committed `.pb.go` is invisible to every test in the suite: the tests
# compile against the committed code, so they keep passing while the schema says something else.
#
# The `count` guard matters. Generation can silently produce nothing (a broken template, a moved
# directory, a plugin that fails without a non-zero exit); the comparison loop then iterates zero
# times and every check "passes". A target that reports success after verifying nothing is worse than
# no target at all, because it is believed.
proto-check:
	@echo "--> Verifying generated protobuf files match the .proto sources ($(PROTO_GOTOOLCHAIN))"
	@$(PROTO_TOOLCHAIN_GUARD)
	@test -n "$(GO_MODULE)" || { echo "    go list -m returned no module path (is go on PATH?): refusing to touch $(PROTO_STAGE)"; exit 1; }
	@rm -rf "$(PROTO_STAGE)"
	@cd proto && go tool github.com/bufbuild/buf/cmd/buf generate --template buf.gen.gogo.yaml
	@status=0; count=0; \
	for f in $$(find "$(PROTO_STAGE)" -type f -name '*.go' 2>/dev/null | sort); do \
		rel=$${f#$(PROTO_STAGE)/}; count=$$((count+1)); \
		if [ ! -f "$$rel" ]; then echo "    absent from the tree: $$rel"; status=1; \
		elif ! cmp -s "$$f" "$$rel"; then echo "    differs: $$rel"; status=1; fi; \
	done; \
	rm -rf "$(PROTO_STAGE)"; find proto -type d -empty -delete; \
	if [ "$$count" -eq 0 ]; then echo "    generation produced no file -- the target verified nothing"; exit 1; fi; \
	if [ "$$status" -ne 0 ]; then echo "    FAIL: run 'make proto-gen' and commit the result"; exit 1; fi; \
	echo "    OK: $$count generated files match the committed tree"

.PHONY: proto-deps proto-gen proto-check

#################
###  Linting  ###
#################

lint:
	@echo "--> Running linter"
	@go tool github.com/golangci/golangci-lint/cmd/golangci-lint run ./... --timeout 15m

lint-fix:
	@echo "--> Running linter and fixing issues"
	@go tool github.com/golangci/golangci-lint/cmd/golangci-lint run ./... --fix --timeout 15m

.PHONY: lint lint-fix

###################
### Development ###
###################

govet:
	@echo Running go vet...
	@go vet ./...

# The scanner is run through `go run` at a pinned version rather than being added to the `tool` block
# of go.mod. Declaring it as a module tool drags golang.org/x/vuln into the module graph, which pulls
# ten golang.org/x/* modules of the chain build forward with it (crypto, net, text, sys, ...): a
# vulnerability scanner must not be able to change what the chain is compiled against. `go run` at an
# explicit version keeps the scan reproducible and the dependency graph unchanged.
#
# `go tool` resolves names from the tool block and rejects a version suffix, so `go tool <path>@latest`
# is not valid syntax, and a bare `govulncheck` call needs a binary that no step puts on PATH. Either
# form would stop `make test` here on a clean clone, before a single test runs; `go run` at a pinned
# version needs neither.
GOVULNCHECK_VERSION ?= v1.6.0

# The scanner's verdict passes through scripts/govulncheck_filter.py, which subtracts the advisories
# listed with a reason in .govulncheck-accepted and refuses every other called advisory. Without it,
# one advisory with "Fixed in: N/A" (a deprecated package the SDK still imports) keeps this target,
# and therefore `make test`, red for good before a single test runs; and the reflex `|| true` would
# also silence the fixable, network-facing ones.
# The scanner writes to a file first, never through a pipe: in `-format json` mode govulncheck exits 0
# even with findings, so any non-zero status is the scanner failing (no network, dead mid-run), and a
# pipe without pipefail would hand the filter a partial stream that has the shape of a measurement.
#
# Two modes, and the difference is what "called" means.
#   source (default): govulncheck builds the call graph of ./... from source. Exact, and heavy: on a
#            GitHub-hosted runner the analysis of this module graph exhausts the machine and the
#            runner is shut down after about eleven minutes. It also cannot
#            see a message handler reached through the SDK's message router (registered at runtime),
#            so it reports such a handler as "imported, not called".
#   binary: builds `dendrad` and scans the binary, where a vulnerable symbol counts when the linker
#            kept it. Two seconds, two hundred megabytes, and it is the artefact operators actually run;
#            a message handler wired into the app is in the binary, so binary mode reports it. Coarser
#            on symbols that are linked but truly unreachable. CI uses this mode.
GOVULNCHECK_MODE ?= source

govulncheck:
	@command -v python3 >/dev/null 2>&1 || { echo "python3 is required by scripts/govulncheck_filter.py"; exit 1; }
	@echo "--> Running govulncheck ($(GOVULNCHECK_VERSION), mode $(GOVULNCHECK_MODE)); accepted advisories: .govulncheck-accepted"
	@t="$$(mktemp)"; \
	 if [ "$(GOVULNCHECK_MODE)" = binary ]; then \
	   go build -o "$$t.dendrad" ./cmd/dendrad || { echo "--> dendrad did not build: nothing was measured"; rm -f "$$t"; exit 1; }; \
	   go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) -mode binary -format json "$$t.dendrad" > "$$t"; rcs=$$?; rm -f "$$t.dendrad"; \
	 else \
	   go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) -format json ./... > "$$t"; rcs=$$?; \
	 fi; \
	 if [ "$$rcs" != 0 ]; then echo "--> govulncheck did not complete (exit $$rcs): nothing was measured"; rm -f "$$t"; exit 1; fi; \
	 python3 scripts/govulncheck_filter.py .govulncheck-accepted < "$$t"; rc=$$?; rm -f "$$t"; exit $$rc

.PHONY: govet govulncheck

# Keep scanner dependencies outside the chain module graph. Callers can put the
# output directory in their task scratch folder with CHAIN_CHECKS_DIR.
CHAIN_CHECKS_DIR ?= $(CURDIR)/.chain-checks
CHAIN_STATICCHECK_VERSION := v0.7.0
CHAIN_GOSEC_VERSION := v2.23.0
# The fuzz steps run a fixed number of executions, never a duration: Go wraps a
# duration in a deadline that a slow baseline crosses, and a red that depends on
# the load of the machine says nothing about the tree. A fresh private corpus
# cache keeps the baseline from growing with every earlier run.
CHAIN_FUZZ_EXECS ?= 500
# The scanners judge nothing when they stop by themselves: gosec v2.23.0 sometimes dies of a race of its own ("concurrent
# map read and map write", exit 2, one run in six on 2026-12-23). Such a run is played once more, and only once.

chain-checks:
	@rm -rf "$(CHAIN_CHECKS_DIR)/fuzzcache"; mkdir -p "$(CHAIN_CHECKS_DIR)/bin"; \
	 export GOTOOLCHAIN=go1.26.12; status=0; \
	 step() { name="$$1"; limit="$$2"; shift 2; timeout "$$limit" "$$@" > "$(CHAIN_CHECKS_DIR)/$$name.log" 2>&1; rc=$$?; printf 'chain-checks: %s exit=%s log=%s/%s.log\n' "$$name" "$$rc" "$(CHAIN_CHECKS_DIR)" "$$name"; if [ "$$rc" -ne 0 ]; then status=1; fi; }; \
	 teststep() { name="$$1"; limit="$$2"; shift 2; timeout "$$limit" python3 scripts/go_test_checked.py --output "$(CHAIN_CHECKS_DIR)/$$name.jsonl" -- "$$@" > "$(CHAIN_CHECKS_DIR)/$$name.log" 2>&1; rc=$$?; printf 'chain-checks: %s exit=%s log=%s/%s.log\n' "$$name" "$$rc" "$(CHAIN_CHECKS_DIR)" "$$name"; if [ "$$rc" -ne 0 ]; then status=1; fi; }; \
	 scanner() { tool="$$1"; shift; for turn in 1 2; do \
	   timeout 300 "$(CHAIN_CHECKS_DIR)/bin/$$tool" "$$@" > "$(CHAIN_CHECKS_DIR)/$$tool.raw" 2> "$(CHAIN_CHECKS_DIR)/$$tool.stderr"; rawrc=$$?; \
	   timeout 30 python3 scripts/static_findings_filter.py --tool "$$tool" --root "$(CURDIR)" --accepted ".$$tool-accepted" --input "$(CHAIN_CHECKS_DIR)/$$tool.raw" --scanner-exit "$$rawrc" > "$(CHAIN_CHECKS_DIR)/$$tool.log" 2>&1; rc=$$?; \
	   case "$$turn.$$rawrc" in 1.2|1.124) printf 'chain-checks: %s stopped by itself (scanner_exit=%s), it is played once more\n' "$$tool" "$$rawrc" ;; *) break ;; esac; \
	   done; printf 'chain-checks: %s exit=%s scanner_exit=%s log=%s/%s.log\n' "$$tool" "$$rc" "$$rawrc" "$(CHAIN_CHECKS_DIR)" "$$tool"; if [ "$$rc" -ne 0 ]; then status=1; fi; }; \
	 export GOBIN="$(CHAIN_CHECKS_DIR)/bin"; \
	 step install-staticcheck 180 go install honnef.co/go/tools/cmd/staticcheck@$(CHAIN_STATICCHECK_VERSION); \
	 step install-gosec 180 go install github.com/securego/gosec/v2/cmd/gosec@$(CHAIN_GOSEC_VERSION); \
	 for pkg in ./x/emission/types ./x/jobs/types ./x/modelregistry/types ./x/emission/keeper ./x/jobs/keeper ./x/modelregistry/keeper; do \
	   label=$$(printf '%s' "$$pkg" | tr '/' '_'); \
	   timeout 90 go test -list '^Fuzz' "$$pkg" > "$(CHAIN_CHECKS_DIR)/list$$label.log" 2>&1; rc=$$?; \
	   if [ "$$rc" -ne 0 ]; then printf 'chain-checks: list%s exit=%s\n' "$$label" "$$rc"; status=1; continue; fi; \
	   targets=$$(sed -n '/^Fuzz[A-Za-z0-9_]*$$/p' "$(CHAIN_CHECKS_DIR)/list$$label.log"); \
	   if [ -z "$$targets" ]; then printf 'chain-checks: list%s exit=1 (no fuzz targets)\n' "$$label"; status=1; fi; \
	   for target in $$targets; do \
	     teststep "seeds$$label-$$target" 90 go test -json -count=1 -run "^$$target$$" -timeout=60s "$$pkg"; \
	     teststep "fuzz$$label-$$target" 180 go test -json -run '^$$' -fuzz "^$$target$$" -fuzztime=$(CHAIN_FUZZ_EXECS)x -parallel=2 -timeout=120s "$$pkg" -args -test.fuzzcachedir="$(CHAIN_CHECKS_DIR)/fuzzcache/$$label-$$target"; \
	   done; \
	 done; \
	 teststep invariants 120 go test -json -count=1 -v -timeout=90s -run '^TestChainChecks(EmissionInvariant|Jobs.*)$$' ./x/emission/keeper ./x/jobs/keeper; \
	 teststep tooling-regressions 90 go test -json -count=1 -timeout=60s -run '^Test(LogRotationFailureReportsAndStopsGrowth|DeadlineAdditionsAssumingHeightAtMost2To32)$$' ./cmd/dendra-alert ./x/jobs/types; \
	 teststep emission-simulation 180 go test -json -count=1 -v -timeout=150s -run '^TestChainChecksEmission(Presence)?Simulation$$' ./x/emission/keeper; \
	 teststep app-simulation 240 go test -json -count=1 -v -timeout=210s -run '^(TestChainChecksSimulation|TestEmissionChecksPresenceSimulation)$$' ./app; \
	 teststep jobs-simulation 240 go test -json -count=1 -v -timeout=210s -run '^TestJobsSimMainnet$$' ./app; \
	 teststep determinism 240 go test -json -count=1 -v -timeout=210s -run '^TestAppStateDeterminism$$' ./app -Enabled=true -NumBlocks=10 -BlockSize=5 -Commit=true -Seed=7; \
	 teststep sanction-replay 120 go test -json -count=1 -v -timeout=90s -run '^TestSanctionReplayAppHashes$$' ./app; \
	 teststep vrf-replay 270 go test -json -count=1 -v -timeout=240s -run '^TestVRFReplayAppHashes$$' ./app; \
	 teststep sealed-real-length-replay 120 go test -json -count=1 -v -timeout=90s -run '^TestSanctionSealedRealLengthReplay$$' ./app; \
	 step filter-tests 60 python3 scripts/test_static_findings_filter.py; \
	 step go-test-runner-tests 90 python3 scripts/test_go_test_checked.py; \
	 step vet 300 go vet ./...; \
	 scanner staticcheck -f json ./...; \
	 scanner gosec -fmt=json ./...; \
	 printf 'chain-checks: complete exit=%s\n' "$$status"; exit "$$status"

.PHONY: chain-checks
