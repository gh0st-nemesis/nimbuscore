# NimbusCore — common development tasks. Run `make help` for the list.

VERSION ?= 0.1.0
BINARIES := nimbusctl nimbus-apiserver nimbus-agent
PROTO_MODULE := github.com/gh0st-nemesis/nimbuscore

.PHONY: help build install test test-race vet fmt fmt-check lint proto deb clean

help: ## Show this help
	@grep -hE '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "} {printf "  %-10s %s\n", $$1, $$2}'

build: ## Build the three binaries into ./bin
	@mkdir -p bin
	@for b in $(BINARIES); do go build -ldflags "-X main.version=$(VERSION)" -o bin/$$b ./cmd/$$b || exit 1; done

PREFIX ?= /usr/local/bin

install: build ## Build and install the binaries into $(PREFIX) (default /usr/local/bin)
	@mkdir -p $(PREFIX)
	@for b in $(BINARIES); do install -m 0755 bin/$$b $(PREFIX)/$$b || exit 1; echo "  $(PREFIX)/$$b"; done

test: ## Run the tests
	go test ./...

test-race: ## Run the tests with the race detector (needs cgo)
	go test -race -count=1 ./...

vet: ## go vet
	go vet ./...

fmt: ## Format the code with gofmt
	gofmt -w .

fmt-check: ## Fail if a file is not gofmt-formatted
	@test -z "$$(gofmt -l .)" || { echo "Not gofmt-formatted:"; gofmt -l .; exit 1; }

lint: fmt-check vet ## fmt-check + vet

proto: ## Regenerate api/v1/*.pb.go (needs protoc, protoc-gen-go, protoc-gen-go-grpc)
	protoc -I api/v1 \
		--go_out=. --go_opt=module=$(PROTO_MODULE) \
		--go-grpc_out=. --go-grpc_opt=module=$(PROTO_MODULE) \
		api/v1/*.proto

deb: ## Build nimbuscore_$(VERSION)_amd64.deb
	./packaging/build-deb.sh $(VERSION)

clean: ## Remove build outputs
	rm -rf bin nimbuscore_*.deb
