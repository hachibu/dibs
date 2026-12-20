FUZZTIME ?= 30s
# nilaway has no tagged releases; pin the pseudo-version of a known-good commit.
NILAWAY_VERSION ?= v0.0.0-20261219224529-b6c9e6a8ff7a
GOVULNCHECK_VERSION ?= v1.11.0
ACTIONLINT_VERSION ?= v1.7.12

.DEFAULT_GOAL := help
.PHONY: help test unit integration fuzz fuzz-one lint nilaway actionlint vuln check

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

check: lint test ## Lint and test (run before pushing)
