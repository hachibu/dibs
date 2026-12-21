FUZZTIME ?= 30s
# nilaway has no tagged releases; pin the pseudo-version of a known-good commit.
NILAWAY_VERSION ?= v0.0.0-20261219224529-b6c9e6a8ff7a
GOVULNCHECK_VERSION ?= v1.11.0
ACTIONLINT_VERSION ?= v1.7.12
# golang.org/x/exp has no tagged releases; pin the pseudo-version of a known-good commit.
GORELEASE_VERSION ?= v0.0.0-20261218190411-d2ce13eaf1d9

# TLC for `make tla`: a pinned tla2tools.jar release, checked against its SHA-256.
TLA_VERSION := v1.8.0
TLA_SHA256 := b6cd3c359d6b9f5ee8af6699fb8e0e87606cbbff644954fbe79fd8f4b68da6f7
TLA_JAR := .tla/tla2tools-$(TLA_VERSION).jar

.DEFAULT_GOAL := help
# Behaviours of the spec that TestSpecTraces replays: the committed corpus (fixed seed),
# and a fresh batch for `make spec-replay` (a new seed each run unless SEED is given).
SPEC_TRACES := internal/lock/testdata/spectraces
SPEC_TRACES_NUM ?= 100
SEED ?= $(shell date +%s)

.PHONY: help test unit integration fuzz fuzz-one lint nilaway actionlint vuln api tla tla-mutex tla-semaphore spec-traces \
	spec-replay check

help: ## List the targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

test: ## Everything offline: race, model, fuzz seeds, contract on the fake (BUCKET=x adds real S3)
	go test -race -count=1 -tags integration ./...
ifneq ($(BUCKET),)
	go test -tags integration -count=1 ./internal/lock -run Contract -dibs.bucket $(BUCKET)
endif

unit: ## Plain go test -race without the integration tag
	go test -race -count=1 ./...

integration: ## Contract test against a real S3 bucket (needs BUCKET=name and AWS credentials)
ifeq ($(BUCKET),)
	$(error BUCKET is required, e.g. make integration BUCKET=my-bucket)
endif
	go test -tags integration -count=1 ./internal/lock -run Contract -dibs.bucket $(BUCKET)

fuzz: ## Fuzz every target for FUZZTIME (default 30s)
	$(MAKE) fuzz-one PKG=./cmd/dibs FUZZ=FuzzParseWithKey
	$(MAKE) fuzz-one PKG=./internal/config FUZZ=FuzzParseLegacy
	$(MAKE) fuzz-one PKG=./internal/config FUZZ=FuzzParseJSON
	$(MAKE) fuzz-one PKG=./internal/lock FUZZ=FuzzDecode
	$(MAKE) fuzz-one PKG=./internal/lock FUZZ=FuzzRoundTrip

fuzz-one: ## Fuzz one target for FUZZTIME (needs PKG=./path and FUZZ=FuzzName)
ifeq ($(and $(PKG),$(FUZZ)),)
	$(error PKG and FUZZ are required, e.g. make fuzz-one PKG=./internal/lock FUZZ=FuzzDecode)
endif
	go test $(PKG) -run '^$$' -fuzz '^$(FUZZ)$$' -fuzztime $(FUZZTIME)

lint: ## golangci-lint, nilaway, actionlint and go mod tidy check
	golangci-lint run ./...
	$(MAKE) nilaway
	$(MAKE) actionlint
	go mod tidy -diff

nilaway: ## Static nil-safety check (go.uber.org/nilaway) on this module
	go run go.uber.org/nilaway/cmd/nilaway@$(NILAWAY_VERSION) -include-pkgs=github.com/hachibu/dibs ./...

vuln: ## Known-vulnerability scan (govulncheck); needs network, not part of lint
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

actionlint: ## Lint the GitHub Actions workflows (rhysd/actionlint)
	go run github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)

# GOPRIVATE: fetch the base release straight from GitHub. Right after a release the Go proxy and
# checksum database answer "not found" for the new tag, and cache that answer for a while.
api: ## gorelease: VERSION must be a valid bump for the API changes since the latest tag
	@base=$$(git tag --list 'v*' --sort=-v:refname | head -n1); \
	version=$$(tr -d '[:space:]' < VERSION); \
	if [ -z "$$version" ]; then echo "api: VERSION is empty" >&2; exit 1; fi; \
	if [ "$$version" = "$$base" ]; then \
		echo "api: VERSION is $$version, the latest tag; bump it to compare the API" >&2; exit 1; \
	fi; \
	if [ -z "$$base" ]; then echo "api: no v* tag found (git fetch --tags?); checking VERSION alone"; fi; \
	echo "api: $${base:-none} -> $$version"; \
	GOPRIVATE=github.com/hachibu/dibs \
	go run golang.org/x/exp/cmd/gorelease@$(GORELEASE_VERSION) -base=$${base:-none} -version=$$version

tla: tla-mutex tla-semaphore ## Model-check the mutex and semaphore specs (spec/) with TLC; needs Java 11+

tla-mutex: $(TLA_JAR) ## Model-check only the mutex spec (spec/Mutex*.cfg)
	spec/check.sh "$(CURDIR)/$(TLA_JAR)" "$(CURDIR)/.tla/states" Mutex

tla-semaphore: $(TLA_JAR) ## Model-check only the semaphore spec (spec/Semaphore*.cfg)
	spec/check.sh "$(CURDIR)/$(TLA_JAR)" "$(CURDIR)/.tla/states" Semaphore

spec-traces: $(TLA_JAR) ## Regenerate the spec behaviours TestSpecTraces replays (needs Java 11+)
	spec/traces.sh "$(CURDIR)/$(TLA_JAR)" "$(CURDIR)/.tla/states" "$(CURDIR)/$(SPEC_TRACES)" \
		$(SPEC_TRACES_NUM) 1 find

spec-replay: $(TLA_JAR) ## Replay a fresh random batch of spec behaviours (SEED=n repeats one)
	@echo "spec-replay: seed $(SEED)"
	spec/traces.sh "$(CURDIR)/$(TLA_JAR)" "$(CURDIR)/.tla/states" "$(CURDIR)/.tla/traces" \
		$(SPEC_TRACES_NUM) $(SEED)
	go test -race -count=1 ./internal/lock -run '^TestSpecTraces$$' \
		-dibs.spectraces "$(CURDIR)/.tla/traces"

$(TLA_JAR):
	mkdir -p .tla
	curl -fsSL -o $@.tmp https://github.com/tlaplus/tlaplus/releases/download/$(TLA_VERSION)/tla2tools.jar
	echo "$(TLA_SHA256)  $@.tmp" | shasum -a 256 -c -
	mv $@.tmp $@

check: lint test ## Lint and test (run before pushing)
