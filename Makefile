GO ?= /usr/local/go/bin/go

.PHONY: build test vet diff install-clean

build:
	$(GO) build -o bin/mat ./cmd/mat

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

# Drift check against a local upstream checkout (env UPSTREAM, default ~/matlab-mcp-server)
diff:
	UPSTREAM=$${UPSTREAM:-$$HOME/matlab-mcp-server} ./scripts/upstream-diff.sh

clean:
	rm -rf bin
