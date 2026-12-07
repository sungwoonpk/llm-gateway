// Command llm-gateway is an LLM gateway: one OpenAI-compatible endpoint in front of several providers.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

const usageText = `llm-gateway - one OpenAI-compatible endpoint in front of several LLM providers

Usage:
  llm-gateway serve  -config FILE [-log-level info]   run the gateway
  llm-gateway mock   [-addr ADDR] [-name NAME] ...     run a mock provider that can be made to fail
  llm-gateway keygen [-id NAME]                        make an API key and the hash to put in the config
  llm-gateway usage  [-addr ADDR] [-by key|team|model|day]  who used how much, from a running gateway's metrics listener
  llm-gateway demo                                     start a mock provider and a gateway, send a few requests
  llm-gateway bench                                    measure what the gateway adds to a request (p50, p90, p99)
  llm-gateway loadtest [-self] [-url URL] [-kill URL]  send load, take a provider down and up, show the success rate

Run a command with -h for its options.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run is main without the process around it, so the tests can drive it.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usageText)
		return 2
	}
	rest := args[1:]
	switch args[0] {
	case "serve":
		return serveCmd(ctx, rest, getenv, stderr)
	case "mock":
		return mockCmd(ctx, rest, getenv, stderr)
	case "keygen":
		return keygenCmd(rest, stdout, stderr)
	case "usage":
		return usageCmd(ctx, rest, stdout, stderr)
	case "demo":
		return demoCmd(ctx, rest, stdout, stderr)
	case "loadtest":
		return loadtestCmd(ctx, rest, stdout, stderr)
	case "bench":
		return benchCmd(ctx, rest, stdout, stderr)
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stdout, usageText)
		return 0
	}
	fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usageText)
	return 2
}
