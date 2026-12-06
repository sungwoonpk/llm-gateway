.PHONY: build test race cover lint fmt vet vuln demo check clean

build:
	go build -trimpath -o bin/llm-gateway ./cmd/llm-gateway

test:
	go test ./... -count=1

race:
	go test -race ./... -count=1

# Coverage of the libraries and the command, with the race detector on, as CI runs it.
cover:
	go test -race ./... -count=1 -coverprofile=cover.out -coverpkg=./...
	go tool cover -func=cover.out | tail -1

fmt:
	gofmt -w .

vet:
	go vet ./...

lint:
	@test -z "$$(gofmt -l .)" || (echo "these files need gofmt:"; gofmt -l .; exit 1)
	go vet ./...
	staticcheck ./...
	errcheck -ignoretests -exclude .errcheck-excludes ./...
	gosec -quiet ./...

vuln:
	govulncheck ./...

demo: build
	./bin/llm-gateway demo

# Everything CI runs on the code, in the order it runs it.
check: lint race vuln

clean:
	rm -rf bin cover.out
