package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/sahilparekh/reya-browser/internal/mcp"
	"github.com/sahilparekh/reya-browser/internal/mcpfront"
)

// mcpServiceFlagsNote says where the settings of the flags `mcp --service` refuses are made.
const mcpServiceFlagsNote = `The background service runs the browsers, so these are its settings:
  window            browser.headless in the configuration file (the service reads it when it
                    starts), or the headless argument of open or session create, per session
  page text cap     mcp.max_tokens in the configuration file, or max_tokens per call
  secrets           the vault, or answer the agent's secret requests in the dashboard or with
                    reya-browser secret provide
`

// runMCPFront serves MCP on stdin and stdout as a front for the background service.
func runMCPFront(s mcpSetup, stdin io.Reader, stdout, stderr io.Writer) int {
	if typedAt(stdin) {
		fmt.Fprint(stderr, mcpTerminalNote)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := serveMCPFront(ctx, s, stdin, stdout)
	if code != 0 {
		fmt.Fprintln(stderr, "reya-browser mcp: stopped with an error; see the log")
	}
	return code
}

// serveMCPFront serves one MCP connection on r and w whose tool calls run on the background
// service of this data directory, over its Unix socket with the agent token. Nothing starts here:
// while the service is not running, calls fail with SERVICE_UNAVAILABLE and the connection stays
// up, so a call made once it runs works.
func serveMCPFront(ctx context.Context, s mcpSetup, r io.Reader, w io.Writer) int {
	paths := pathsFor(s.Config, s.Dirs)
	cfg := s.Config
	front := mcpfront.New(mcpfront.Options{
		Dial: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", paths.Socket)
		},
		// The agent token only: a front is an agent.
		Token: func() (string, error) {
			return tokenFor(cfg.Server.APIToken, paths.AgentTokenFile, "server.api_token_file", false, false)
		},
		Logger: s.Log,
	})
	s.Log.Info("serving MCP as a front for the background service", "socket", paths.Socket)
	// The same tool list, instructions and checks as the in-process server: the registry here
	// only describes the tools; their calls run on the service.
	srv, err := mcp.New(mcp.Options{
		Registry:     cliTools(),
		Forward:      front.Forward,
		OnDisconnect: front.Disconnect,
		Version:      version,
		Instructions: mcp.Instructions,
		Tools:        cfg.MCP.Tools,
		Prefix:       cfg.MCP.ToolPrefix,
		Structured:   cfg.MCP.Structured,
		Logger:       s.Log,
	})
	if err != nil {
		s.Log.Error("mcp server", "err", err)
		return 1
	}
	if err := srv.Serve(ctx, r, w); err != nil && !errors.Is(err, context.Canceled) {
		s.Log.Error("mcp connection", "err", err)
		return 1
	}
	return 0
}
