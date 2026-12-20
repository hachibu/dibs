FUZZTIME ?= 30s

.DEFAULT_GOAL := help
.PHONY: help test unit integration fuzz lint check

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
	go test ./cmd/dibs -run '^$$' -fuzz '^FuzzParseWithKey$$' -fuzztime $(FUZZTIME)
	go test ./internal/config -run '^$$' -fuzz '^FuzzParseLegacy$$' -fuzztime $(FUZZTIME)
	go test ./internal/config -run '^$$' -fuzz '^FuzzParseJSON$$' -fuzztime $(FUZZTIME)
	go test ./internal/lock -run '^$$' -fuzz '^FuzzDecode$$' -fuzztime $(FUZZTIME)
	go test ./internal/lock -run '^$$' -fuzz '^FuzzRoundTrip$$' -fuzztime $(FUZZTIME)

lint: ## golangci-lint and go mod tidy check
	golangci-lint run ./...
	go mod tidy -diff

check: lint test ## Lint and test (run before pushing)
