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

func TestVersionCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"version"}, strings.NewReader(""), &stdout, &stderr, nil)
	assert.Equal(t, exitOK, code)
	assert.Contains(t, stdout.String(), "walmart-mcp")
}

func TestSetSessionAndStatus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WALMART_SESSION_DIR", dir)

	curlInput := `curl 'https://www.walmart.com/orchestra/orders/graphql/getOrder/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef?variables=%7B%7D' -b 'CID=a; SPID=b; auth=c'`

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-account", "jason", "set-session", "-no-verify"}, strings.NewReader(curlInput), &stdout, &stderr, nil)
	require.Equal(t, exitOK, code, stderr.String())

	var saveOut map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &saveOut))
	assert.Equal(t, "jason", saveOut["account"])
	assert.Equal(t, true, saveOut["ready"])

	cookiePath := filepath.Join(dir, "cookies-jason.json")
	_, err := os.Stat(cookiePath)
	require.NoError(t, err)

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"-account", "jason", "status"}, strings.NewReader(""), &stdout, &stderr, nil)
	require.Equal(t, exitOK, code, stderr.String())

	var statusOut map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &statusOut))
	assert.Equal(t, "jason", statusOut["account"])
	assert.Equal(t, true, statusOut["ready"])
}

func TestUnknownCommandReturnsUsageExit(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"nope"}, strings.NewReader(""), &stdout, &stderr, nil)
	assert.Equal(t, exitUsage, code)
}

func TestCLIOrdersOrderAndLedger(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WALMART_SESSION_DIR", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies-jason.json"), []byte(`{}`), 0o600))

	stub := &stubClient{
		orders: []walmart.OrderSummary{{OrderID: "2000111", ItemCount: 2}},
		order:  &walmart.Order{ID: "2000111", DisplayID: "2000-111"},
		ledger: &walmart.OrderLedger{OrderID: "2000111"},
	}
	factory := func(string) (accounts.WalmartAPI, error) { return stub, nil }

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-account", "jason", "orders", "-limit", "5"}, strings.NewReader(""), &stdout, &stderr, factory)
	require.Equal(t, exitOK, code, stderr.String())
	assert.Contains(t, stdout.String(), "2000111")

	stdout.Reset()
	code = run(context.Background(), []string{"-account", "jason", "order", "2000111"}, strings.NewReader(""), &stdout, &stderr, factory)
	require.Equal(t, exitOK, code, stderr.String())
	assert.Contains(t, stdout.String(), "2000-111")

	stdout.Reset()
	code = run(context.Background(), []string{"-account", "jason", "ledger", "2000111"}, strings.NewReader(""), &stdout, &stderr, factory)
	require.Equal(t, exitOK, code, stderr.String())
	assert.Contains(t, stdout.String(), "2000111")
}
