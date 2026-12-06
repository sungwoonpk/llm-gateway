package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/httpserve"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

func mockCmd(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) int {
	fs := flag.NewFlagSet("mock", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "127.0.0.1:9001", "address to listen on")
	name := fs.String("name", "mock", "name that appears in every reply")
	faults := fs.String("faults", "", `initial faults as JSON, for example '{"error_rate":0.2,"latency_ms":50}'`)
	seed := fs.Uint64("seed", 1, "seed for the error draws")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var f mock.Faults
	if *faults != "" {
		dec := json.NewDecoder(strings.NewReader(*faults))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&f); err != nil {
			fmt.Fprintln(stderr, "mock: -faults:", err)
			return 2
		}
	}
	// The key the mock demands comes from the environment, like every other secret here.
	m := mock.New(mock.Options{Name: *name, APIKey: getenv("MOCK_API_KEY"), Seed: *seed, Faults: f})
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintln(stderr, "mock:", err)
		return 1
	}
	fmt.Fprintf(stderr, "mock provider %q listening on http://%s/v1 (faults: PUT /__mock/faults)\n", *name, ln.Addr())
	if err := httpserve.Serve(ctx, ln, m, 5*time.Second); err != nil {
		fmt.Fprintln(stderr, "mock:", err)
		return 1
	}
	return 0
}
