# The unkernel release the test images come from; it matches the kernel
# bundle github.com/goccy/linuxwasm2go carries.
UNKERNEL_RELEASE ?= v0.3.0-261207-8a09fc1
UNKERNEL_URL     := https://github.com/pithings/unkernel/releases/download/$(UNKERNEL_RELEASE)
ALPINE_SHA256    := 8ed3ab20d0e2124f5e77d530c72688c4d2bdd0e092e1febac06e3379dff5cc23

# Project tools run through tools/go.mod, so that a contributor and a CI
# runner use the same version; never through an ambient PATH.
LINT := go tool -modfile=tools/go.mod golangci-lint

.PHONY: testdata test lint cover guest

# lint runs golangci-lint (.golangci.yml) once for each GOOS/GOARCH of
# LINT_PLATFORMS, so that a file built for one platform only (the JIT's
# code and the guest's end are arm64's) is checked on any host. The
# linter is built for the host (`go tool -n`) and run with each
# platform, since `go tool` would build it for the platform in the
# environment.
#
# The files of no platform it lints are formatted all the same (gofmt),
# and those of the race detector's build are linted as such once.
LINT_PLATFORMS ?= linux/arm64 linux/amd64 darwin/arm64
lint: export GOWORK = off
lint:
	@set -e; unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then echo "not gofmt-formatted:"; echo "$$unformatted"; exit 1; fi; \
	lint=$$($(subst go tool,go tool -n,$(LINT))); \
	for platform in $(LINT_PLATFORMS); do \
		echo "golangci-lint $$platform"; \
		GOOS=$${platform%%/*} GOARCH=$${platform##*/} $$lint run ./...; \
	done; \
	echo "golangci-lint linux/arm64 -race"; \
	GOOS=linux GOARCH=arm64 $$lint run --build-tags race ./...

# cover runs the tests with the coverage of every package of the
# module, whichever package's tests run it, and fails below COVER_MIN
# percent of the statements. The guest's end (internal/hostprog/guest)
# does not count: it is a program that runs inside the guest, whose
# work the tests see through the machines that run it, not as coverage.
# The total is read from `go tool cover -func`, whose last line is
# "total: (statements) N%"; a report without that line fails too.
COVER_MIN      ?= 90
COVER_PROFILE  ?= coverage.out
comma          := ,
empty          :=
space          := $(empty) $(empty)
COVER_PACKAGES  = $(subst $(space),$(comma),$(strip $(filter-out %/internal/hostprog/guest,$(shell GOWORK=off go list ./...))))
cover: export GOWORK = off
cover: testdata
	go test -count=1 -timeout 60m -coverpkg=$(COVER_PACKAGES) -coverprofile=$(COVER_PROFILE) ./...
	@total=$$(go tool cover -func=$(COVER_PROFILE) | awk '$$1 == "total:" { sub(/%$$/, "", $$3); print $$3 }'); \
	if [ -z "$$total" ]; then echo "no total in the coverage report"; exit 1; fi; \
	echo "coverage: $$total% of statements (minimum $(COVER_MIN)%)"; \
	awk -v total="$$total" -v min="$(COVER_MIN)" 'BEGIN { exit !(total + 0 >= min + 0) }'

# guest builds the guest's end of host programs, which the module
# carries built: an executable for the guest's processor. Build it again
# after a change to internal/hostprog/guest or internal/hostprog/wire.
guest:
	GOWORK=off GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath \
		-ldflags='-s -w -buildid=' -o internal/hostprog/guest.linux-arm64 ./internal/hostprog/guest

# testdata fetches the distribution image the tests boot and verifies it.
testdata: testdata/alpine.erofs

testdata/alpine.erofs:
	mkdir -p testdata
	curl -fsSL -o $@.download $(UNKERNEL_URL)/alpine.erofs
	echo "$(ALPINE_SHA256)  $@.download" | shasum -a 256 -c -
	mv $@.download $@

test: testdata
	go test ./...
