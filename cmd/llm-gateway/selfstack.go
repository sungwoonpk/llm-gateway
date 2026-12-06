package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/httpserve"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
)

// selfOptions describe an in-process topology: an OpenAI-protocol mock, an Anthropic-protocol mock and a gateway in
// front of them, all on free local ports. The demo, the load test and the benchmark each run one, so none of them
// needs anything installed or started first.
type selfOptions struct {
	OpenAI, Claude mock.Faults
	// Config returns the gateway's configuration as JSON, given the addresses (host:port) of the two mocks.
	Config func(openaiAddr, claudeAddr string) string
	// Log receives the gateway's access log as JSON lines. Nil discards it.
	Log io.Writer
	// Setup may change the gateway before it serves, for example to turn on telemetry. The function it returns, if
	// any, runs when the stack stops.
	Setup func(ctx context.Context, cfg *config.Config, gw *gateway.Gateway) (stop func(), err error)
}

// selfStack is a running topology.
type selfStack struct {
	GatewayAddr, OpenAIAddr, ClaudeAddr string
	Gateway                             *gateway.Gateway
	OpenAI, Claude                      *mock.Mock

	stop      context.CancelFunc
	stopSetup func()
	done      chan struct{}
}

func startSelf(ctx context.Context, o selfOptions) (*selfStack, error) {
	lns := make([]net.Listener, 0, 3)
	closeAll := func() {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}
	for range 3 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			closeAll()
			return nil, err
		}
		lns = append(lns, ln)
	}
	lnOpenAI, lnClaude, lnGateway := lns[0], lns[1], lns[2]

	cfg, err := config.Parse([]byte(o.Config(lnOpenAI.Addr().String(), lnClaude.Addr().String())))
	if err != nil {
		closeAll()
		return nil, err
	}
	providers, err := provider.Build(cfg.Providers, func(string) string { return "" })
	if err != nil {
		closeAll()
		return nil, err
	}
	log := o.Log
	if log == nil {
		log = io.Discard
	}
	gw, err := gateway.New(cfg, providers, slog.New(slog.NewJSONHandler(log, nil)))
	if err != nil {
		closeAll()
		return nil, err
	}
	var stopSetup func()
	if o.Setup != nil {
		if stopSetup, err = o.Setup(ctx, cfg, gw); err != nil {
			closeAll()
			return nil, err
		}
	}

	openai := mock.New(mock.Options{Name: "mock-openai", Faults: o.OpenAI})
	claude := mock.New(mock.Options{Name: "mock-anthropic", Faults: o.Claude})
	ctx, stop := context.WithCancel(ctx)
	s := &selfStack{
		GatewayAddr: lnGateway.Addr().String(), OpenAIAddr: lnOpenAI.Addr().String(), ClaudeAddr: lnClaude.Addr().String(),
		Gateway: gw, OpenAI: openai, Claude: claude, stop: stop, stopSetup: stopSetup, done: make(chan struct{}, 3),
	}
	for _, x := range []struct {
		ln net.Listener
		h  http.Handler
	}{{lnOpenAI, openai}, {lnClaude, claude}, {lnGateway, gw}} {
		go func() { _ = httpserve.Serve(ctx, x.ln, x.h, time.Second); s.done <- struct{}{} }()
	}
	return s, nil
}

// Stop shuts the three servers down and waits for them.
func (s *selfStack) Stop() {
	s.stop()
	for range 3 {
		<-s.done
	}
	if s.stopSetup != nil {
		s.stopSetup()
	}
}

func (s *selfStack) String() string {
	return fmt.Sprintf("gateway %s, mock-openai %s, mock-anthropic %s", s.GatewayAddr, s.OpenAIAddr, s.ClaudeAddr)
}
