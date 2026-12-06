GOLANGCI_LINT_VERSION ?= v2.15.0
GOVULNCHECK_VERSION   ?= v1.10.0
GORELEASE_VERSION     ?= v0.0.0-20261204235906-32bfc6760be1
REDIS_ADDR            ?= localhost:6379
COVERAGE_MIN          ?= 85

.PHONY: all fmt lint test cover test-integration api-check vuln tidy redis-up redis-down record-histories

all: lint test

## fmt: format code and imports
fmt:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) fmt ./...

## lint: run golangci-lint (same version as CI)
lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...

## test: unit, workflow and replay tests with the race detector
test:
	go test -race -count=1 ./...

## cover: tests with coverage of the library packages (examples excluded); fails below COVERAGE_MIN percent
cover:
	go test -race -count=1 -coverprofile=coverage.out $$(go list ./... | grep -v /examples/)
	@go tool cover -func=coverage.out | awk -v min=$(COVERAGE_MIN) '/^total:/ { sub("%", "", $$NF); print "total coverage: " $$NF "% (minimum " min "%)"; exit ($$NF + 0 < min) }'

## test-integration: tests against a Temporal dev server and Redis (make redis-up first)
test-integration:
	REDIS_ADDR=$(REDIS_ADDR) INTEGRATION_REQUIRE_REDIS=1 go test -tags integration -race -count=1 -timeout 10m ./integration/

## api-check: compare the exported API with the last release (commit first); incompatible changes must be listed under Breaking
api-check:
	GORELEASE_VERSION=$(GORELEASE_VERSION) VERSION=$(VERSION) BASE=$(BASE) ./scripts/api-check.sh

## vuln: report known vulnerabilities in reachable code
vuln:
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

## tidy: tidy go.mod / go.sum
tidy:
	go mod tidy

## redis-up / redis-down: throwaway Redis for integration tests
redis-up:
	docker run -d --rm --name temporal-common-redis -p 6379:6379 redis:7-alpine
redis-down:
	docker stop temporal-common-redis

## record-histories: re-record replay fixtures after an intentional, versioned workflow change
record-histories:
	go test -tags record_histories -run TestRecordHistories -count=1 ./examples/loan-disbursement/
	go test -tags 'integration record_histories' -run TestRecordHistories -count=1 ./integration/
