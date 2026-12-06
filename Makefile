.PHONY: build test race cover lint fmt vet vuln demo loadtest bench check clean stack-up stack-down traffic failover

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

# Load, then a provider goes down and comes back, all in one process. Prints the success rate and latency of each phase.
loadtest: build
	./bin/llm-gateway loadtest -self -rate 50 -duration 30s -min-success 0.99

# What the gateway adds to a request, at p50, p90 and p99. About two and a half minutes.
bench: build
	./bin/llm-gateway bench

# The gateway, mocks, Redis, Prometheus, Tempo and Grafana. Grafana is at http://127.0.0.1:3000 (dashboard "LLM Gateway").
stack-up:
	docker compose -f examples/compose/compose.yaml up -d --build

stack-down:
	docker compose -f examples/compose/compose.yaml down -v

# A minute of mixed requests to the stack, so the dashboard has something to show.
traffic:
	sh scripts/send-traffic.sh 60

# The same outage under load, against the compose stack: watch it on the dashboard at http://127.0.0.1:3000.
failover: build
	sh scripts/check-failover.sh 90

# Everything CI runs on the code, in the order it runs it.
check: lint race vuln

clean:
	rm -rf bin cover.out
