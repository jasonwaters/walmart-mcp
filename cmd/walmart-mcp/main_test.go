package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	walmart "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/jasonwaters/walmart-mcp/internal/accounts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubClient struct {
	orders []walmart.OrderSummary
	order  *walmart.Order
	ledger *walmart.OrderLedger
}

func (s *stubClient) GetPurchaseHistory(context.Context, walmart.PurchaseHistoryRequest) (*walmart.PurchaseHistoryResponse, error) {
	return &walmart.PurchaseHistoryResponse{}, nil
}
func (s *stubClient) GetRecentOrders(context.Context, int) ([]walmart.OrderSummary, error) {
	return s.orders, nil
}
func (s *stubClient) SearchOrders(context.Context, string, int) ([]walmart.OrderSummary, error) {
	return s.orders, nil
}
func (s *stubClient) GetOrderAutoDetect(context.Context, string) (*walmart.Order, error) {
	return s.order, nil
}
func (s *stubClient) GetOrderWithGroup(context.Context, string, string, bool) (*walmart.Order, error) {
	return s.order, nil
}
func (s *stubClient) GetOrderLedger(context.Context, string) (*walmart.OrderLedger, error) {
	return s.ledger, nil
}

const sampleCurl = `curl 'https://www.walmart.com/orchestra/orders/graphql/getOrder/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef?variables=%7B%7D' -b 'CID=a; SPID=b; auth=c'`

func runCLI(args []string, stdin string, factory accounts.ClientFactory) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), runConfig{
		Args:    args,
		Stdin:   strings.NewReader(stdin),
		Stdout:  &stdout,
		Stderr:  &stderr,
		Factory: factory,
	})
	return code, stdout.String(), stderr.String()
}

func TestVersionCommand(t *testing.T) {
	code, stdout, _ := runCLI([]string{"version"}, "", nil)
	assert.Equal(t, exitOK, code)
	assert.Contains(t, stdout, "walmart-mcp")
}

func TestSetSessionCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WALMART_SESSION_DIR", dir)

	code, stdout, stderr := runCLI([]string{"-account", "jason", "set-session", "-no-verify"}, sampleCurl, nil)
	require.Equal(t, exitOK, code, stderr)

	var saveOut map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &saveOut))
	assert.Equal(t, "jason", saveOut["account"])
	assert.Equal(t, true, saveOut["ready"])

	_, err := os.Stat(filepath.Join(dir, "cookies-jason.json"))
	require.NoError(t, err)
}

func TestSetSessionRejectsOversizedInput(t *testing.T) {
	t.Setenv("WALMART_SESSION_DIR", t.TempDir())
	oversized := strings.Repeat("a", maxCurlInputBytes+1)

	code, _, stderr := runCLI([]string{"-account", "jason", "set-session", "-no-verify"}, oversized, nil)
	assert.Equal(t, exitError, code)
	assert.Contains(t, stderr, "exceeds maximum size")
}

func TestStatusCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WALMART_SESSION_DIR", dir)
	code, _, stderr := runCLI([]string{"-account", "jason", "set-session", "-no-verify"}, sampleCurl, nil)
	require.Equal(t, exitOK, code, stderr)

	code, stdout, stderr := runCLI([]string{"-account", "jason", "status"}, "", nil)
	require.Equal(t, exitOK, code, stderr)

	var statusOut map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &statusOut))
	assert.Equal(t, "jason", statusOut["account"])
	assert.Equal(t, true, statusOut["ready"])
}

func TestUnknownCommandReturnsUsageExit(t *testing.T) {
	code, _, _ := runCLI([]string{"nope"}, "", nil)
	assert.Equal(t, exitUsage, code)
}

func setupStubCLI(t *testing.T) accounts.ClientFactory {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("WALMART_SESSION_DIR", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies-jason.json"), []byte(`{}`), 0o600))

	stub := &stubClient{
		orders: []walmart.OrderSummary{{OrderID: "2000111", ItemCount: 2}},
		order:  &walmart.Order{ID: "2000111", DisplayID: "2000-111"},
		ledger: &walmart.OrderLedger{OrderID: "2000111"},
	}
	return func(string) (accounts.WalmartAPI, error) { return stub, nil }
}

func TestCLIOrdersCommand(t *testing.T) {
	factory := setupStubCLI(t)
	code, stdout, stderr := runCLI([]string{"-account", "jason", "orders", "-limit", "5"}, "", factory)
	require.Equal(t, exitOK, code, stderr)
	assert.Contains(t, stdout, "2000111")
}

func TestCLIOrderCommand(t *testing.T) {
	factory := setupStubCLI(t)
	code, stdout, stderr := runCLI([]string{"-account", "jason", "order", "2000111"}, "", factory)
	require.Equal(t, exitOK, code, stderr)
	assert.Contains(t, stdout, "2000-111")
}

func TestCLILedgerCommand(t *testing.T) {
	factory := setupStubCLI(t)
	code, stdout, stderr := runCLI([]string{"-account", "jason", "ledger", "2000111"}, "", factory)
	require.Equal(t, exitOK, code, stderr)
	assert.Contains(t, stdout, "2000111")
}
