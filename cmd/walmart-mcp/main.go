// Command walmart-mcp reads Walmart.com order history via walmart-client-go
// and serves it over MCP (stdio or Streamable HTTP).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	walmart "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/jasonwaters/walmart-mcp/internal/accounts"
	"github.com/jasonwaters/walmart-mcp/internal/server"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

const (
	exitOK      = 0
	exitError   = 1
	exitUsage   = 2
	exitAuth    = 3
	exitBlocked = 4

	transportStdio          = "stdio"
	transportStreamableHTTP = "streamable-http"

	maxCurlInputBytes   = 1 << 20
	readHeaderTimeout   = 10 * time.Second
	shutdownGracePeriod = 5 * time.Second
)

const usage = `walmart-mcp reads your walmart.com order history and serves it over MCP.

Usage: walmart-mcp [flags] <command> [arguments]

Commands:
  set-session [-no-verify]
                       save a browser session: pipe a DevTools "Copy as cURL" of a
                       walmart.com getOrder request on stdin; verified before saving
  status               show saved session metadata (no network)
  orders [-limit N] [-search TERM]
                       list recent orders or search by item as JSON
  order ORDER_ID       print full details for one order as JSON
  ledger ORDER_ID      print finalized payment ledger for one order as JSON
  mcp [-transport stdio|streamable-http] [-host ADDR] [-port PORT]
                       serve Walmart orders over MCP
  version              print the version

Flags:
  -session FILE        override cookie file (default $WALMART_SESSION, else
                       $WALMART_SESSION_DIR/cookies-<account>.json)
  -account NAME        saved account name in $WALMART_SESSION_DIR (default "default");
                       directory defaults to ~/.config/walmart-mcp
  -v                   enable debug logging to stderr

Exit status: 0 ok, 1 error, 2 usage, 3 session missing/expired, 4 bot challenge (HTTP 456).
`

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

type app struct {
	stdin   io.Reader
	stdout  io.Writer
	stderr  io.Writer
	logger  *slog.Logger
	account string
	manager *accounts.Manager
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, nil))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, factory accounts.ClientFactory) int {
	flags := flag.NewFlagSet("walmart-mcp", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { _, _ = fmt.Fprint(stderr, usage) }

	sessionFile := flags.String("session", "", "")
	account := flags.String("account", "", "")
	verbose := flags.Bool("v", false, "")
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() == 0 {
		flags.Usage()
		return exitUsage
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	resolvedSessionFile := *sessionFile
	if resolvedSessionFile == "" && *account == "" {
		resolvedSessionFile = os.Getenv("WALMART_SESSION")
	}
	resolvedAccount := *account
	if resolvedAccount == "" {
		resolvedAccount = "default"
	}
	sessionDir := resolveSessionDir()

	if factory == nil {
		factory = accounts.DefaultClientFactory(logger)
	}

	a := &app{
		stdin:   stdin,
		stdout:  stdout,
		stderr:  stderr,
		logger:  logger,
		account: resolvedAccount,
		manager: accounts.NewManager(accounts.Config{
			SessionDir:     sessionDir,
			SessionFile:    resolvedSessionFile,
			DefaultAccount: resolvedAccount,
			Factory:        factory,
		}),
	}

	command, rest := flags.Arg(0), flags.Args()[1:]
	var err error
	switch command {
	case "set-session":
		err = a.setSession(ctx, rest)
	case "status":
		err = a.status()
	case "orders":
		err = a.orders(ctx, rest)
	case "order":
		err = a.order(ctx, rest)
	case "ledger":
		err = a.ledger(ctx, rest)
	case "mcp":
		err = a.serveMCP(ctx, rest)
	case "version":
		_, err = fmt.Fprintln(stdout, "walmart-mcp", version)
	case "help", "-h", "--help":
		flags.Usage()
	default:
		_, _ = fmt.Fprintf(stderr, "walmart-mcp: unknown command %q\n\n", command)
		flags.Usage()
		return exitUsage
	}
	return a.exitCode(err)
}

func resolveSessionDir() string {
	if dir := os.Getenv("WALMART_SESSION_DIR"); dir != "" {
		return dir
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "walmart-mcp")
	}
	return ""
}

func (a *app) exitCode(err error) int {
	var usageErr usageError
	switch {
	case err == nil:
		return exitOK
	case errors.As(err, &usageErr):
		_, _ = fmt.Fprintf(a.stderr, "walmart-mcp: %v\n", err)
		return exitUsage
	case errors.Is(err, accounts.ErrNoSessions):
		_, _ = fmt.Fprintf(a.stderr, "walmart-mcp: %v\n", err)
		return exitAuth
	case errors.Is(err, walmart.ErrBotChallenge):
		_, _ = fmt.Fprintf(a.stderr, "walmart-mcp: %v\nRefresh cookies from a browser getOrder cURL with: walmart-mcp set-session\n", err)
		return exitBlocked
	default:
		_, _ = fmt.Fprintf(a.stderr, "walmart-mcp: %v\n", err)
		return exitError
	}
}

func (a *app) printJSON(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func (a *app) setSession(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("set-session", flag.ContinueOnError)
	flags.SetOutput(a.stderr)
	noVerify := flags.Bool("no-verify", false, "skip live verification against walmart.com before saving")
	if err := flags.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if flags.NArg() != 0 {
		return usageError{"usage: walmart-mcp [-account NAME] set-session [-no-verify]"}
	}

	targetPath, err := a.manager.PathFor(a.account)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(a.stdin, maxCurlInputBytes))
	if err != nil {
		return err
	}
	res, err := accounts.SaveFromCurl(ctx, raw, a.account, targetPath, !*noVerify, a.logger)
	if err != nil {
		return err
	}
	return a.printJSON(res)
}

func (a *app) status() error {
	path, err := a.manager.PathFor(a.account)
	if err != nil {
		return err
	}
	st, err := accounts.ReadStatus(a.account, path, time.Now())
	if err != nil {
		return err
	}
	return a.printJSON(st)
}

func (a *app) orders(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("orders", flag.ContinueOnError)
	flags.SetOutput(a.stderr)
	limit := flags.Int("limit", 10, "number of orders to fetch")
	search := flags.String("search", "", "optional search term")
	if err := flags.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if flags.NArg() != 0 {
		return usageError{"usage: walmart-mcp orders [-limit N] [-search TERM]"}
	}

	var list []walmart.OrderSummary
	err := a.manager.WithClient(a.account, func(_ string, client accounts.WalmartAPI) error {
		var fetchErr error
		if strings.TrimSpace(*search) != "" {
			list, fetchErr = client.SearchOrders(ctx, strings.TrimSpace(*search), *limit)
		} else {
			list, fetchErr = client.GetRecentOrders(ctx, *limit)
		}
		return fetchErr
	})
	if err != nil {
		return err
	}
	if list == nil {
		list = []walmart.OrderSummary{}
	}
	return a.printJSON(list)
}

func (a *app) order(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError{"usage: walmart-mcp order ORDER_ID"}
	}
	var order *walmart.Order
	err := a.manager.WithClient(a.account, func(_ string, client accounts.WalmartAPI) error {
		var fetchErr error
		order, fetchErr = client.GetOrderAutoDetect(ctx, args[0])
		return fetchErr
	})
	if err != nil {
		return err
	}
	return a.printJSON(order)
}

func (a *app) ledger(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError{"usage: walmart-mcp ledger ORDER_ID"}
	}
	var ledger *walmart.OrderLedger
	err := a.manager.WithClient(a.account, func(_ string, client accounts.WalmartAPI) error {
		var fetchErr error
		ledger, fetchErr = client.GetOrderLedger(ctx, args[0])
		return fetchErr
	})
	if err != nil {
		return err
	}
	return a.printJSON(ledger)
}

func (a *app) serveMCP(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("mcp", flag.ContinueOnError)
	flags.SetOutput(a.stderr)
	transport := flags.String("transport", transportStdio, "transport: stdio or streamable-http")
	host := flags.String("host", "127.0.0.1", "listen host for streamable-http")
	port := flags.Int("port", 8000, "listen port for streamable-http")
	if err := flags.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if flags.NArg() != 0 {
		return usageError{"usage: walmart-mcp mcp [-transport stdio|streamable-http] [-host ADDR] [-port PORT]"}
	}

	names, def, err := a.manager.Discover()
	if err != nil {
		return err
	}
	srv := server.New(a.manager, a.logger, version)

	switch *transport {
	case transportStdio:
		if len(names) == 0 {
			return fmt.Errorf("%w in %s (save one with: walmart-mcp set-session)", accounts.ErrNoSessions, a.manager.SessionDir())
		}
		a.logger.Info("serving Walmart orders over MCP", "transport", transportStdio, "accounts", strings.Join(names, ","), "default", def)
		return srv.NewMCPServer().Run(ctx, &mcp.StdioTransport{})

	case transportStreamableHTTP:
		if *port < 1 || *port > 65535 {
			return usageError{fmt.Sprintf("port must be between 1 and 65535, not %d", *port)}
		}
		addr := net.JoinHostPort(*host, strconv.Itoa(*port))
		httpServer := &http.Server{
			Addr:              addr,
			Handler:           srv.NewHTTPHandler(),
			ReadHeaderTimeout: readHeaderTimeout,
		}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGracePeriod)
			defer cancel()
			_ = httpServer.Shutdown(shutdownCtx)
		}()
		a.logger.Info("serving Walmart orders over MCP", "transport", transportStreamableHTTP, "addr", addr, "accounts", strings.Join(names, ","), "default", def)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil

	default:
		return usageError{fmt.Sprintf("transport must be %s or %s, not %q", transportStdio, transportStreamableHTTP, *transport)}
	}
}
