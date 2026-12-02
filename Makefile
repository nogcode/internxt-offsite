LDFLAGS := -s -w
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"
GOLANGCI_LINT := github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.9.0

.PHONY: build build-arm64 test test-umask lint vuln tools integration live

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

vuln:
	go run $(GOVULNCHECK) ./...

tools:
	scripts/dev-tools.sh

integration:
	PATH="$(CURDIR)/.tools/bin:$(PATH)" IXO_LIVE= go test -tags integration -count=1 -timeout 15m ./test/integration/... ./internal/verify/ ./internal/transport/

# live talks to the real Internxt account (inxt:dev/ in your rclone config); never run in CI
live:
	PATH="$(CURDIR)/.tools/bin:$(PATH)" IXO_LIVE=1 go test -tags integration -run '^TestLive$$' -count=1 -v -timeout 20m ./test/integration/
