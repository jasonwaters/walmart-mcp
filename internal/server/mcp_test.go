package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	walmart "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/jasonwaters/walmart-mcp/internal/accounts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeWalmart struct {
	historyResp  *walmart.PurchaseHistoryResponse
	historyPages []*walmart.PurchaseHistoryResponse
	historyErr   error
	historyCalls int
	lastReq      walmart.PurchaseHistoryRequest

	searchRes []walmart.OrderSummary
	searchErr error

	orderRes   *walmart.Order
	orderErr   error
	orderCalls int

	ledgerRes *walmart.OrderLedger
	ledgerErr error
}

func (f *fakeWalmart) GetPurchaseHistory(_ context.Context, req walmart.PurchaseHistoryRequest) (*walmart.PurchaseHistoryResponse, error) {
	f.lastReq = req
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	if len(f.historyPages) > 0 {
		idx := f.historyCalls
		f.historyCalls++
		if idx < len(f.historyPages) {
			return f.historyPages[idx], nil
		}
		return &walmart.PurchaseHistoryResponse{}, nil
	}
	return f.historyResp, nil
}

func (f *fakeWalmart) GetRecentOrders(_ context.Context, _ int) ([]walmart.OrderSummary, error) {
	return f.searchRes, f.searchErr
}

func (f *fakeWalmart) SearchOrders(_ context.Context, _ string, _ int) ([]walmart.OrderSummary, error) {
	return f.searchRes, f.searchErr
}

func (f *fakeWalmart) GetOrderAutoDetect(_ context.Context, _ string) (*walmart.Order, error) {
	f.orderCalls++
	return f.orderRes, f.orderErr
}

func (f *fakeWalmart) GetOrderWithGroup(_ context.Context, _, _ string, _ bool) (*walmart.Order, error) {
	f.orderCalls++
	return f.orderRes, f.orderErr
}

func (f *fakeWalmart) GetOrderLedger(_ context.Context, _ string) (*walmart.OrderLedger, error) {
	return f.ledgerRes, f.ledgerErr
}

func setupTestServerWithDir(t *testing.T, dir string, fake *fakeWalmart) (*Server, *mcp.ClientSession) {
	t.Helper()
	mgr := accounts.NewManager(accounts.Config{
		SessionDir:     dir,
		DefaultAccount: "jason",
		Factory:        func(string) (accounts.WalmartAPI, error) { return fake, nil },
	})
	srv := New(mgr, nil, "test")

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx := context.Background()
	_, err := srv.NewMCPServer().Connect(ctx, serverTransport, nil)
	require.NoError(t, err)

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	return srv, session
}

func setupTestServer(t *testing.T, fake *fakeWalmart) (*Server, *mcp.ClientSession) {
	t.Helper()
	dir := t.TempDir()
	cookieJSON := `{
		"cookies": {
			"CID": {"value": "x", "essential": true},
			"SPID": {"value": "y", "essential": true},
			"auth": {"value": "z", "essential": true}
		},
		"last_update": "2026-12-11T10:00:00Z",
		"request_profile": {"get_order_hash": "abcd"}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies-jason.json"), []byte(cookieJSON), 0o600))
	return setupTestServerWithDir(t, dir, fake)
}

func makeHistoryPage(nextCursor string, orderIDs ...string) *walmart.PurchaseHistoryResponse {
	resp := &walmart.PurchaseHistoryResponse{}
	resp.Data.OrderHistoryV2.PageInfo.NextPageCursor = nextCursor
	for _, id := range orderIDs {
		resp.Data.OrderHistoryV2.OrderGroups = append(resp.Data.OrderHistoryV2.OrderGroups, walmart.OrderSummary{OrderID: id})
	}
	return resp
}

func TestHealthEndpoint(t *testing.T) {
	srv, _ := setupTestServer(t, &fakeWalmart{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)

	srv.NewHTTPHandler().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"ok"}`, rec.Body.String())
}

func TestListOrdersTool(t *testing.T) {
	resp := makeHistoryPage("", "2000123")
	fake := &fakeWalmart{historyResp: resp}
	_, session := setupTestServer(t, fake)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_orders",
		Arguments: map[string]any{
			"limit":      5,
			"order_type": "IN_STORE",
			"since":      "2026-12-01",
			"until":      "2026-12-11",
		},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)

	var out listOrdersOutput
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
	assert.Equal(t, "jason", out.Account)
	assert.Len(t, out.Orders, 1)
	assert.Equal(t, "2000123", out.Orders[0].OrderID)
	assert.False(t, out.HasMore)
	require.NotNil(t, fake.lastReq.Type)
	assert.Equal(t, "IN_STORE", *fake.lastReq.Type)
	assert.NotNil(t, fake.lastReq.MinTimestamp)
	assert.NotNil(t, fake.lastReq.MaxTimestamp)
}

func TestListOrdersPagination(t *testing.T) {
	t.Run("stops_at_max_pages_with_has_more_true", func(t *testing.T) {
		fake := &fakeWalmart{
			historyPages: []*walmart.PurchaseHistoryResponse{
				makeHistoryPage("cursor-2", "order-1"),
				makeHistoryPage("cursor-3", "order-2"),
			},
		}
		_, session := setupTestServer(t, fake)

		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "list_orders",
			Arguments: map[string]any{"max_pages": 2},
		})
		require.NoError(t, err)
		require.False(t, result.IsError)

		var out listOrdersOutput
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
		assert.Equal(t, 2, fake.historyCalls)
		assert.Len(t, out.Orders, 2)
		assert.True(t, out.HasMore)
	})

	t.Run("stops_early_when_cursor_exhausted", func(t *testing.T) {
		fake := &fakeWalmart{
			historyPages: []*walmart.PurchaseHistoryResponse{
				makeHistoryPage("cursor-2", "order-1"),
				makeHistoryPage("", "order-2"),
			},
		}
		_, session := setupTestServer(t, fake)

		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "list_orders",
			Arguments: map[string]any{"max_pages": 5},
		})
		require.NoError(t, err)
		require.False(t, result.IsError)

		var out listOrdersOutput
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
		assert.Equal(t, 2, fake.historyCalls)
		assert.Len(t, out.Orders, 2)
		assert.False(t, out.HasMore)
	})
}

func TestSearchOrdersTool(t *testing.T) {
	fake := &fakeWalmart{
		searchRes: []walmart.OrderSummary{{OrderID: "999", ItemCount: 2}},
	}
	_, session := setupTestServer(t, fake)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search_orders",
		Arguments: map[string]any{"query": "cheese"},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)

	var out searchOrdersOutput
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
	assert.Equal(t, "cheese", out.Query)
	assert.Len(t, out.Orders, 1)
}

func TestSearchOrdersValidationErrors(t *testing.T) {
	_, session := setupTestServer(t, &fakeWalmart{})

	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"blank_query", map[string]any{"query": "   "}, "query is required"},
		{"limit_too_high", map[string]any{"query": "milk", "limit": 500}, "limit must be between"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      "search_orders",
				Arguments: tc.args,
			})
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, tc.want)
		})
	}
}

func TestGetOrderTool(t *testing.T) {
	fake := &fakeWalmart{
		orderRes: &walmart.Order{
			ID:        "2000123",
			DisplayID: "2000-123",
			PriceDetails: &walmart.OrderPriceDetails{
				GrandTotal: &walmart.PriceLineItem{Value: 42.50, DisplayValue: "$42.50"},
			},
		},
	}
	_, session := setupTestServer(t, fake)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_order",
		Arguments: map[string]any{"order_id": "2000123"},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)

	var out getOrderOutput
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
	assert.Equal(t, "2000123", out.Order.ID)
	assert.Equal(t, 42.50, out.Order.PriceDetails.GrandTotal.Value)
	assert.False(t, out.Cached)
	assert.Equal(t, 1, fake.orderCalls)

	// Second call hits local disk cache without calling Walmart again.
	cachedRes, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_order",
		Arguments: map[string]any{"order_id": "2000123"},
	})
	require.NoError(t, err)
	var cachedOut getOrderOutput
	require.NoError(t, json.Unmarshal([]byte(cachedRes.Content[0].(*mcp.TextContent).Text), &cachedOut))
	assert.True(t, cachedOut.Cached)
	assert.Equal(t, 1, fake.orderCalls)

	// refresh: true bypasses the cache.
	refreshedRes, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_order",
		Arguments: map[string]any{"order_id": "2000123", "refresh": true},
	})
	require.NoError(t, err)
	var refreshedOut getOrderOutput
	require.NoError(t, json.Unmarshal([]byte(refreshedRes.Content[0].(*mcp.TextContent).Text), &refreshedOut))
	assert.False(t, refreshedOut.Cached)
	assert.Equal(t, 2, fake.orderCalls)
}

func TestGetOrderRequiresOrderID(t *testing.T) {
	_, session := setupTestServer(t, &fakeWalmart{})
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_order",
		Arguments: map[string]any{"order_id": "   "},
	})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, "order_id is required")
}

func TestGetOrderLedgerTool(t *testing.T) {
	fake := &fakeWalmart{
		ledgerRes: &walmart.OrderLedger{
			OrderID: "2000123",
			PaymentMethods: []walmart.PaymentMethodCharges{
				{PaymentType: "CREDITCARD", CardType: "VISA", LastFour: "1234", FinalCharges: []float64{20.00, 5.00}, TotalCharged: 25.00},
			},
		},
	}
	_, session := setupTestServer(t, fake)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_order_ledger",
		Arguments: map[string]any{"order_id": "2000123"},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)

	var out getOrderLedgerOutput
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
	assert.Equal(t, "1234", out.Ledger.PaymentMethods[0].LastFour)
	assert.Equal(t, 25.00, out.Ledger.PaymentMethods[0].TotalCharged)
}

func TestGetOrderLedgerRequiresOrderID(t *testing.T) {
	_, session := setupTestServer(t, &fakeWalmart{})
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_order_ledger",
		Arguments: map[string]any{"order_id": ""},
	})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, "order_id is required")
}

func TestLoginStatusTool(t *testing.T) {
	_, session := setupTestServer(t, &fakeWalmart{})

	t.Run("all_accounts", func(t *testing.T) {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "login_status"})
		require.NoError(t, err)
		require.False(t, result.IsError)

		var out loginStatusOutput
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
		require.Len(t, out.Logins, 1)
		assert.Equal(t, "jason", out.Logins[0].Account)
		assert.True(t, out.Logins[0].Ready)
	})

	t.Run("unknown_account_returns_error", func(t *testing.T) {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "login_status",
			Arguments: map[string]any{"account": "missing"},
		})
		require.NoError(t, err)
		assert.True(t, result.IsError)
		assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, `no saved Walmart session "missing"`)
	})

	t.Run("empty_session_dir_returns_no_sessions_error", func(t *testing.T) {
		_, emptySession := setupTestServerWithDir(t, t.TempDir(), &fakeWalmart{})
		result, err := emptySession.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "login_status",
			Arguments: map[string]any{"account": "jason"},
		})
		require.NoError(t, err)
		assert.True(t, result.IsError)
		assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, accounts.ErrNoSessions.Error())
	})
}

func TestBotChallengeErrorMessage(t *testing.T) {
	fake := &fakeWalmart{orderErr: errors.Join(walmart.ErrBotChallenge, errors.New("HTTP 456"))}
	_, session := setupTestServer(t, fake)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_order",
		Arguments: map[string]any{"order_id": "2000123"},
	})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, "set-session")
}

func TestStreamableHTTPEndToEnd(t *testing.T) {
	fake := &fakeWalmart{historyResp: makeHistoryPage("", "2000555")}
	srv, _ := setupTestServer(t, fake)

	ts := httptest.NewServer(srv.NewHTTPHandler())
	defer ts.Close()

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "http-test-client", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp"}, nil)
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	tools, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	toolNames := make([]string, 0, len(tools.Tools))
	for _, tool := range tools.Tools {
		toolNames = append(toolNames, tool.Name)
	}
	assert.ElementsMatch(t, []string{
		"list_orders",
		"search_orders",
		"get_order",
		"get_order_ledger",
		"login_status",
	}, toolNames)

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_orders",
		Arguments: map[string]any{"limit": 10},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)

	var out listOrdersOutput
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
	assert.Equal(t, "jason", out.Account)
	require.Len(t, out.Orders, 1)
	assert.Equal(t, "2000555", out.Orders[0].OrderID)
}

func TestListOrdersValidationErrors(t *testing.T) {
	_, session := setupTestServer(t, &fakeWalmart{})
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"invalid_order_type", map[string]any{"order_type": "CURBSIDE"}, "order_type must be"},
		{"invalid_since", map[string]any{"since": "12/01/2026"}, "invalid since date"},
		{"invalid_until", map[string]any{"until": "not-a-date"}, "invalid until date"},
		{"limit_too_high", map[string]any{"limit": 500}, "limit must be between"},
		{"max_pages_too_high", map[string]any{"max_pages": 50}, "max_pages must be between"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      "list_orders",
				Arguments: tc.args,
			})
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, tc.want)
		})
	}
}

func TestGetOrderWithExplicitGroupAndRefunds(t *testing.T) {
	fake := &fakeWalmart{
		orderRes: &walmart.Order{
			ID: "2000999",
			Groups: []walmart.OrderGroup{
				{
					ID: "2",
					Categories: []walmart.OrderCategory{
						{
							Items: []walmart.OrderItem{
								{ID: "item-1", ReturnID: "ret-1", Quantity: 1},
							},
						},
					},
				},
			},
		},
	}
	_, session := setupTestServer(t, fake)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "get_order",
		Arguments: map[string]any{
			"order_id":    "2000999",
			"group_id":    "2",
			"is_in_store": false,
		},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)

	var out getOrderOutput
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
	assert.Equal(t, "2000999", out.Order.ID)
	require.Len(t, out.RefundedItems, 1)
	assert.Equal(t, "ret-1", out.RefundedItems[0].ReturnID)
}

func TestFormatToolErrorVariants(t *testing.T) {
	assert.Contains(t, formatToolError(errors.New("access denied - cookies expired")).Error(), "MCP Session Sync")
	assert.Contains(t, formatToolError(errors.New("rate limited")).Error(), "wait before retrying")
	assert.Contains(t, formatToolError(walmart.ErrBotChallenge).Error(), "bot protection")
	assert.Contains(t, formatToolError(errors.New(`HTTP 412: {"appId":"PXu6b0qd2S"}`)).Error(), "MCP Session Sync")
}
