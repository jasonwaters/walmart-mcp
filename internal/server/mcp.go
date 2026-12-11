package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	walmart "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/jasonwaters/walmart-mcp/internal/accounts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultListLimit = 10
	maxListLimit     = 100
	defaultMaxPages  = 1
	maxPagesLimit    = 10
	maxPeekBodyBytes = 1 << 20
	dateLayout       = "2006-01-02"
)

var (
	closedWorld = false
	validTypes  = map[string]string{
		"in_store": "IN_STORE",
		"delivery": "DELIVERY",
		"pickup":   "PICKUP",
	}
)

// Server wraps the session Manager and exposes Walmart order history over MCP.
type Server struct {
	accounts *accounts.Manager
	logger   *slog.Logger
	version  string
}

// New constructs a Server bound to the given accounts Manager.
func New(mgr *accounts.Manager, logger *slog.Logger, version string) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if version == "" {
		version = "dev"
	}
	return &Server{
		accounts: mgr,
		logger:   logger,
		version:  version,
	}
}

// NewMCPServer builds an MCP server instance with all Walmart tools registered.
func (s *Server) NewMCPServer() *mcp.Server {
	srv := mcp.NewServer(
		&mcp.Implementation{Name: "walmart-orders", Title: "Walmart orders", Version: s.version},
		&mcp.ServerOptions{Instructions: s.instructions()},
	)
	readsWalmart := &mcp.ToolAnnotations{ReadOnlyHint: true}

	s.registerListOrders(srv, readsWalmart)
	s.registerSearchOrders(srv, readsWalmart)
	s.registerGetOrder(srv, readsWalmart)
	s.registerGetOrderLedger(srv, readsWalmart)
	s.registerLoginStatus(srv)

	return srv
}

// NewHTTPHandler returns an http.Handler serving GET /health and Streamable HTTP MCP at /mcp.
func (s *Server) NewHTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return s.NewMCPServer()
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
		Logger:    s.logger,
	})
	mux.Handle("/mcp", s.logMCPRequest(mcpHandler))
	return mux
}

func (s *Server) instructions() string {
	base := `Reads the user's own walmart.com order history (in-store, delivery, and pickup).
Use list_orders or search_orders to find orders, get_order for item-level prices/tax/tips/refunds, and get_order_ledger for actual posted credit-card charges (especially when an order was split into multiple bank charges or modified).
Requests to Walmart are rate-limited (2s between order calls, 10s between ledger calls), so fetch only the orders you need.`

	names, def, err := s.accounts.Discover()
	if err != nil || len(names) == 0 {
		return base + "\nNo Walmart sessions are saved yet; use login_status to check once configured."
	}
	return fmt.Sprintf("%s\nSaved accounts: %s (default: %s).", base, strings.Join(names, ", "), def)
}

type listOrdersInput struct {
	Account   string `json:"account,omitempty" jsonschema:"which saved Walmart account to use; omit for the default"`
	Limit     int    `json:"limit,omitempty" jsonschema:"orders per page, 1 to 100 (default 10)"`
	MaxPages  int    `json:"max_pages,omitempty" jsonschema:"maximum pages to fetch, 1 to 10 (default 1)"`
	OrderType string `json:"order_type,omitempty" jsonschema:"filter by IN_STORE, DELIVERY, PICKUP, or all (default)"`
	Since     string `json:"since,omitempty" jsonschema:"earliest order date inclusive, YYYY-MM-DD"`
	Until     string `json:"until,omitempty" jsonschema:"latest order date inclusive, YYYY-MM-DD"`
}

type listOrdersOutput struct {
	Account string                 `json:"account"`
	Orders  []walmart.OrderSummary `json:"orders"`
	HasMore bool                   `json:"has_more" jsonschema:"true when older orders exist beyond max_pages"`
}

func (s *Server) registerListOrders(srv *mcp.Server, annotations *mcp.ToolAnnotations) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_orders",
		Title:       "List Walmart orders",
		Description: "Lists Walmart orders (in-store, delivery, and pickup), newest first, with order IDs, group IDs, dates, store info, and item summaries.",
		Annotations: annotations,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listOrdersInput) (*mcp.CallToolResult, listOrdersOutput, error) {
		req, maxPages, err := buildHistoryRequest(in)
		if err != nil {
			return nil, listOrdersOutput{}, err
		}

		var out listOrdersOutput
		err = s.accounts.WithClient(in.Account, func(account string, client accounts.WalmartAPI) error {
			orders, hasMore, fetchErr := fetchOrderPages(ctx, client, req, maxPages)
			if fetchErr != nil {
				return fetchErr
			}
			out = listOrdersOutput{Account: account, Orders: orders, HasMore: hasMore}
			return nil
		})
		if err != nil {
			return nil, listOrdersOutput{}, formatToolError(err)
		}
		return nil, out, nil
	})
}

func buildHistoryRequest(in listOrdersInput) (walmart.PurchaseHistoryRequest, int, error) {
	limit := cmp.Or(in.Limit, defaultListLimit)
	if limit < 1 || limit > maxListLimit {
		return walmart.PurchaseHistoryRequest{}, 0, fmt.Errorf("limit must be between 1 and %d, got %d", maxListLimit, limit)
	}
	maxPages := cmp.Or(in.MaxPages, defaultMaxPages)
	if maxPages < 1 || maxPages > maxPagesLimit {
		return walmart.PurchaseHistoryRequest{}, 0, fmt.Errorf("max_pages must be between 1 and %d, got %d", maxPagesLimit, maxPages)
	}

	req := walmart.PurchaseHistoryRequest{Limit: limit}

	if kind := strings.TrimSpace(strings.ToLower(in.OrderType)); kind != "" && kind != "all" {
		normalized, ok := validTypes[kind]
		if !ok {
			return walmart.PurchaseHistoryRequest{}, 0, fmt.Errorf("order_type must be all, IN_STORE, DELIVERY, or PICKUP (got %q)", in.OrderType)
		}
		req.Type = &normalized
	}

	if in.Since != "" {
		t, err := time.ParseInLocation(dateLayout, in.Since, time.Local)
		if err != nil {
			return walmart.PurchaseHistoryRequest{}, 0, fmt.Errorf("invalid since date %q (want YYYY-MM-DD)", in.Since)
		}
		ts := t.Unix()
		req.MinTimestamp = &ts
	}
	if in.Until != "" {
		t, err := time.ParseInLocation(dateLayout, in.Until, time.Local)
		if err != nil {
			return walmart.PurchaseHistoryRequest{}, 0, fmt.Errorf("invalid until date %q (want YYYY-MM-DD)", in.Until)
		}
		// End of the specified local day.
		ts := t.AddDate(0, 0, 1).Unix() - 1
		req.MaxTimestamp = &ts
	}

	return req, maxPages, nil
}

func fetchOrderPages(ctx context.Context, client accounts.WalmartAPI, req walmart.PurchaseHistoryRequest, maxPages int) ([]walmart.OrderSummary, bool, error) {
	orders := []walmart.OrderSummary{}
	cursor := ""
	hasMore := false

	for page := 0; page < maxPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		req.Cursor = cursor
		resp, err := client.GetPurchaseHistory(ctx, req)
		if err != nil {
			return nil, false, err
		}
		orders = append(orders, resp.Data.OrderHistoryV2.OrderGroups...)
		cursor = resp.Data.OrderHistoryV2.PageInfo.NextPageCursor
		if cursor == "" {
			return orders, false, nil
		}
		hasMore = true
	}
	return orders, hasMore, nil
}

type searchOrdersInput struct {
	Account string `json:"account,omitempty" jsonschema:"which saved Walmart account to use; omit for the default"`
	Query   string `json:"query" jsonschema:"item name or keyword to search for in Walmart order history"`
	Limit   int    `json:"limit,omitempty" jsonschema:"maximum orders to return, 1 to 100 (default 10)"`
}

type searchOrdersOutput struct {
	Account string                 `json:"account"`
	Query   string                 `json:"query"`
	Orders  []walmart.OrderSummary `json:"orders"`
}

func (s *Server) registerSearchOrders(srv *mcp.Server, annotations *mcp.ToolAnnotations) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search_orders",
		Title:       "Search Walmart orders",
		Description: "Searches Walmart order history for orders containing a specific item or keyword.",
		Annotations: annotations,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchOrdersInput) (*mcp.CallToolResult, searchOrdersOutput, error) {
		query := strings.TrimSpace(in.Query)
		if query == "" {
			return nil, searchOrdersOutput{}, errors.New("query is required")
		}
		limit := cmp.Or(in.Limit, defaultListLimit)
		if limit < 1 || limit > maxListLimit {
			return nil, searchOrdersOutput{}, fmt.Errorf("limit must be between 1 and %d, got %d", maxListLimit, limit)
		}

		var out searchOrdersOutput
		err := s.accounts.WithClient(in.Account, func(account string, client accounts.WalmartAPI) error {
			orders, fetchErr := client.SearchOrders(ctx, query, limit)
			if fetchErr != nil {
				return fetchErr
			}
			if orders == nil {
				orders = []walmart.OrderSummary{}
			}
			out = searchOrdersOutput{Account: account, Query: query, Orders: orders}
			return nil
		})
		if err != nil {
			return nil, searchOrdersOutput{}, formatToolError(err)
		}
		return nil, out, nil
	})
}

type getOrderInput struct {
	Account   string `json:"account,omitempty" jsonschema:"which saved Walmart account to use; omit for the default"`
	OrderID   string `json:"order_id" jsonschema:"Walmart order ID from list_orders or search_orders"`
	GroupID   string `json:"group_id,omitempty" jsonschema:"optional groupId from list_orders; defaults to 0"`
	IsInStore *bool  `json:"is_in_store,omitempty" jsonschema:"true for in-store receipt, false for delivery/pickup; omit to auto-detect"`
}

type getOrderOutput struct {
	Account       string              `json:"account"`
	Order         *walmart.Order      `json:"order"`
	RefundedItems []walmart.OrderItem `json:"refunded_items,omitempty"`
}

func (s *Server) registerGetOrder(srv *mcp.Server, annotations *mcp.ToolAnnotations) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_order",
		Title:       "Get a Walmart order",
		Description: "Gets full details for one Walmart order: items with prices and quantities, subtotal, tax, driver tip, total with tip, refunded items, store info, and payment methods.",
		Annotations: annotations,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getOrderInput) (*mcp.CallToolResult, getOrderOutput, error) {
		orderID := strings.TrimSpace(in.OrderID)
		if orderID == "" {
			return nil, getOrderOutput{}, errors.New("order_id is required")
		}

		var out getOrderOutput
		err := s.accounts.WithClient(in.Account, func(account string, client accounts.WalmartAPI) error {
			var order *walmart.Order
			var fetchErr error
			if in.IsInStore != nil {
				groupID := cmp.Or(strings.TrimSpace(in.GroupID), "0")
				order, fetchErr = client.GetOrderWithGroup(ctx, orderID, groupID, *in.IsInStore)
			} else {
				order, fetchErr = client.GetOrderAutoDetect(ctx, orderID)
			}
			if fetchErr != nil {
				return fetchErr
			}
			out = getOrderOutput{
				Account:       account,
				Order:         order,
				RefundedItems: order.GetRefundedItems(),
			}
			return nil
		})
		if err != nil {
			return nil, getOrderOutput{}, formatToolError(err)
		}
		return nil, out, nil
	})
}

type getOrderLedgerInput struct {
	Account string `json:"account,omitempty" jsonschema:"which saved Walmart account to use; omit for the default"`
	OrderID string `json:"order_id" jsonschema:"Walmart order ID from list_orders or search_orders"`
}

type getOrderLedgerOutput struct {
	Account string               `json:"account"`
	Ledger  *walmart.OrderLedger `json:"ledger"`
}

func (s *Server) registerGetOrderLedger(srv *mcp.Server, annotations *mcp.ToolAnnotations) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_order_ledger",
		Title:       "Get Walmart order payment ledger",
		Description: "Gets the finalized payment charges for a Walmart order (individual split credit card charges, charge dates, card last 4 digits, tip charges, and Walmart Cash) for matching bank transactions.",
		Annotations: annotations,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getOrderLedgerInput) (*mcp.CallToolResult, getOrderLedgerOutput, error) {
		orderID := strings.TrimSpace(in.OrderID)
		if orderID == "" {
			return nil, getOrderLedgerOutput{}, errors.New("order_id is required")
		}

		var out getOrderLedgerOutput
		err := s.accounts.WithClient(in.Account, func(account string, client accounts.WalmartAPI) error {
			ledger, fetchErr := client.GetOrderLedger(ctx, orderID)
			if fetchErr != nil {
				return fetchErr
			}
			out = getOrderLedgerOutput{Account: account, Ledger: ledger}
			return nil
		})
		if err != nil {
			return nil, getOrderLedgerOutput{}, formatToolError(err)
		}
		return nil, out, nil
	})
}

type loginStatusInput struct {
	Account string `json:"account,omitempty" jsonschema:"one saved account; omit for all"`
}

type loginStatusOutput struct {
	Logins []accounts.SessionStatus `json:"logins"`
}

func (s *Server) registerLoginStatus(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "login_status",
		Title:       "Walmart login status",
		Description: "Shows the saved Walmart accounts, cookie counts, and age of the captured browser session without contacting Walmart.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &closedWorld},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in loginStatusInput) (*mcp.CallToolResult, loginStatusOutput, error) {
		names, _, err := s.accounts.Discover()
		if err != nil {
			return nil, loginStatusOutput{}, err
		}

		now := time.Now()
		out := loginStatusOutput{Logins: []accounts.SessionStatus{}}
		for _, name := range names {
			if in.Account != "" && in.Account != name {
				continue
			}
			path, err := s.accounts.PathFor(name)
			if err != nil {
				return nil, out, err
			}
			st, err := accounts.ReadStatus(name, path, now)
			if err != nil {
				return nil, out, err
			}
			out.Logins = append(out.Logins, st)
		}

		if in.Account != "" && len(out.Logins) == 0 {
			if len(names) == 0 {
				return nil, out, fmt.Errorf("%w in %s (save one with: walmart-mcp set-session)", accounts.ErrNoSessions, s.accounts.SessionDir())
			}
			return nil, out, fmt.Errorf("no saved Walmart session %q (have: %s)", in.Account, strings.Join(names, ", "))
		}
		return nil, out, nil
	})
}

func formatToolError(err error) error {
	msg := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, accounts.ErrNoSessions):
		return err
	case errors.Is(err, walmart.ErrBotChallenge) || strings.Contains(msg, "456"):
		return fmt.Errorf("%w. Walmart's bot protection triggered; refresh cookies from a browser getOrder cURL via 'walmart-mcp set-session'", err)
	case strings.Contains(msg, "access denied") || strings.Contains(msg, "cookies expired") || strings.Contains(msg, "cookies might be stale"):
		return fmt.Errorf("%w. The saved Walmart session has expired; refresh cookies from a browser getOrder cURL via 'walmart-mcp set-session'", err)
	case strings.Contains(msg, "rate limited"):
		return fmt.Errorf("%w. Walmart rate-limited this request; wait before retrying", err)
	default:
		return err
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) logMCPRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.logger == nil || !s.logger.Enabled(r.Context(), slog.LevelDebug) {
			next.ServeHTTP(w, r)
			return
		}
		rpcMethod := peekRPCMethod(r)
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.logger.Debug("mcp http request",
			"http_method", r.Method,
			"rpc_method", rpcMethod,
			"status", rec.status,
		)
	})
}

func peekRPCMethod(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPeekBodyBytes))
	_ = r.Body.Close()
	if err != nil {
		return ""
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var peek struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &peek) != nil {
		return ""
	}
	return peek.Method
}
