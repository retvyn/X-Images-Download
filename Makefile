.PHONY: check go-mod-pure fmt-check vet lint test build

check: go-mod-pure fmt-check vet lint test

go-mod-pure:
	@if grep -Eq '^[[:space:]]*require\b' go.mod; then \
		echo "go.mod must remain zero-dependency (stdlib only)" >&2; \
		exit 1; \
	fi

fmt-check:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "The following Go files are not formatted with gofmt:" >&2; \
		printf '%s\n' "$$unformatted" >&2; \
		exit 1; \
	fi

vet:
	go vet ./...

lint:
	golangci-lint config verify
	golangci-lint run ./...

test:
	go test -race -count=1 ./...

build:
	go build -trimpath -ldflags="-s -w" -o bin/x-images-download ./cmd/x-images-download
