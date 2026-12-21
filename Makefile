LDFLAGS := -s -w
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"
GOLANGCI_LINT := github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.9.0
ACTIONLINT := github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
ZIZMOR := ghcr.io/zizmorcore/zizmor:1.33.1@sha256:ecd3ffe6158de1322e05a044ed43749bee12b1dccb7e1a7859bc6ac4b2a1c516

.PHONY: build build-arm64 test test-umask lint lint\:write vuln tools integration live

build: build-arm64
	$(GOBUILD) -o bin/internxt-offsite ./cmd/internxt-offsite

build-arm64:
	GOOS=linux GOARCH=arm64 $(GOBUILD) -o bin/internxt-offsite-linux-arm64 ./cmd/internxt-offsite

test:
	go test -race -cover ./...

# fixtures and t.TempDir inherit the umask: the suite must pass under a loose and a strict one
test-umask:
	for u in 002 077; do (umask $$u && go test -race -count=1 ./...) || exit 1; done

lint:
	go run $(GOLANGCI_LINT) run
	go run $(ACTIONLINT)
	docker run --rm --network none -v "$(CURDIR):/repo:ro" -w /repo $(ZIZMOR) --offline --no-progress .

# make lint:write rewrites the Go files with the formatters make lint checks (gofumpt, goimports)
lint\:write:
	go run $(GOLANGCI_LINT) fmt

vuln:
	go run $(GOVULNCHECK) ./...

# restic and rclone in .tools/bin, pinned and checked by the tool's own install
tools:
	go run ./cmd/internxt-offsite install --base-dir "$(CURDIR)/.tools" >/dev/null

integration:
	PATH="$(CURDIR)/.tools/bin:$(PATH)" IXO_LIVE= go test -tags integration -count=1 -timeout 10m ./test/integration/... ./internal/verify/ ./internal/transport/

# live talks to the real Internxt account (inxt:dev/ in your rclone config); never run in CI
live:
	PATH="$(CURDIR)/.tools/bin:$(PATH)" IXO_LIVE=1 go test -tags integration -run '^TestLive$$' -count=1 -v -timeout 20m ./test/integration/
