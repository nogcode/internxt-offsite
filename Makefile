LDFLAGS := -s -w
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"
GOLANGCI_LINT := github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.9.0
GREMLINS := github.com/go-gremlins/gremlins/cmd/gremlins@v0.10.1
ACTIONLINT := github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
ZIZMOR := ghcr.io/zizmorcore/zizmor:1.33.1@sha256:ecd3ffe6158de1322e05a044ed43749bee12b1dccb7e1a7859bc6ac4b2a1c516
TEST_TMP := $(HOME)/.cache/internxt-offsite-tests# not /tmp: the snapshot and disk tests skip off Btrfs
# empty in CI, where the machine is thrown away
SANDBOX = bwrap --ro-bind / / --dev /dev --proc /proc --tmpfs /tmp --tmpfs "$(HOME)/.config" --unshare-net --unshare-pid --die-with-parent \
	--bind "$$tmp" "$$tmp" --bind "$$(go env GOCACHE)" "$$(go env GOCACHE)" \
	env -u GOTMPDIR TMPDIR="$$tmp" XDG_CACHE_HOME="$$tmp" GOCACHE="$$(go env GOCACHE)" PATH="$$(go env GOROOT)/bin:$(PATH)"
# tests that are cut short leave read-only snapshots (a subvolume is always inode 256), which rm cannot delete
CLEAN = find "$$tmp" -type d -inum 256 -exec btrfs property set {} ro false \; ; chmod -R u+rwX "$$tmp"; rm -rf "$$tmp"

.PHONY: build build-arm64 test test-umask mutation btrfs-tmp lint lint\:write vuln tools integration live

build: build-arm64
	$(GOBUILD) -o bin/internxt-offsite ./cmd/internxt-offsite

build-arm64:
	GOOS=linux GOARCH=arm64 $(GOBUILD) -o bin/internxt-offsite-linux-arm64 ./cmd/internxt-offsite

test:
	go test -race -cover ./...

# fixtures and t.TempDir inherit the umask: the suite must pass under a loose and a strict one
test-umask:
	for u in 002 077; do (umask $$u && go test -race -count=1 ./...) || exit 1; done

# breaks the code on purpose and lists the breaks no unit test notices: in what the branch changed, or with
# ARGS="./internal/sets", ARGS="--mutant <id>". A broken copy of this tool may delete or upload anything,
# so it runs with no network, the disk read-only and no rclone config. A report, not a gate: see AGENTS.md.
mutation:
	GOBIN="$(CURDIR)/.tools/bin" go install $(GREMLINS)
	mkdir -p "$(TEST_TMP)"
	tmp=$$(mktemp -d "$(TEST_TMP)/XXXXXX") && trap '$(CLEAN)' EXIT && trap 'exit 130' HUP INT TERM && \
	$(SANDBOX) .tools/bin/gremlins unleash --cross-package --schemata --retry-timed-out --test-memory-limit 2G --invert-bitwise --invert-loopctrl \
		--output-statuses lc $(or $(ARGS),--diff origin/main)

# for CI, whose disk is ext4: mounts a Btrfs image to use as TMPDIR
btrfs-tmp:
	sudo apt-get install -y btrfs-progs >/dev/null
	mkdir -p "$(TEST_TMP)"
	truncate -s 8G "$(TEST_TMP).img"
	mkfs.btrfs -q "$(TEST_TMP).img"
	sudo mount -o loop "$(TEST_TMP).img" "$(TEST_TMP)"
	sudo chown "$$(id -u)" "$(TEST_TMP)"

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
