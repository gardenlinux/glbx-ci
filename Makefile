.PHONY: all build cross test vet fmt clean

BIN := $(CURDIR)/bin
CMDS := glbx-ci-rdzv glbx-ci-ui glbx-ci-scheduler glbx-ci-worker glbx-ci-gha
VERSION ?= $(shell git describe --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/gardenlinux/glbx-ci/internal/cliutil.Version=$(VERSION)
export GOTOOLCHAIN := local
export CGO_ENABLED := 0

all: fmt vet test build

build:
	@mkdir -p $(BIN)
	@for c in $(CMDS); do go build -ldflags "$(LDFLAGS)" -o $(BIN)/$$c ./cmd/$$c || exit 1; done

# Static binaries for every runner architecture (dist/<arch>/).
cross:
	@for a in amd64 arm64; do mkdir -p dist/$$a; \
	  for c in $(CMDS); do GOOS=linux GOARCH=$$a go build -ldflags "$(LDFLAGS)" -o dist/$$a/$$c ./cmd/$$c || exit 1; done; done

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

clean:
	rm -rf $(BIN) dist
