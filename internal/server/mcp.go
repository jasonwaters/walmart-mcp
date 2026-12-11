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
	"path/filepath"
	"strings"
	"time"

	walmart "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/jasonwaters/walmart-mcp/internal/accounts"
	"github.com/jasonwaters/walmart-mcp/internal/cache"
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

// Option configures optional Server behavior.
type Option func(*Server)

// WithSessionUploadToken enables POST /session and GET /session/status protected by a static token.
func WithSessionUploadToken(token string) Option {
	return func(s *Server) {
		if trimmed := strings.TrimSpace(token); trimmed != "" {
			s.verifyUploadToken = staticTokenVerifier(trimmed)
		}
	}
}

// WithSessionUploadBcryptHash enables POST /session and GET /session/status protected by a bcrypt hash.
func WithSessionUploadBcryptHash(hash string) Option {
	return func(s *Server) {
		if trimmed := strings.TrimSpace(hash); trimmed != "" {
			s.verifyUploadToken = bcryptTokenVerifier(trimmed)
		}
	}
}

// WithCookieSaver overrides the persistence/verification implementation for POST /session.
func WithCookieSaver(saver CookieSaver) Option {
	return func(s *Server) {
		if saver != nil {
			s.cookieSaver = saver
		}
	}
}

// WithPacer configures randomized jitter pacing before live Walmart calls.
func WithPacer(pacer *Pacer) Option {
	return func(s *Server) {
		s.pacer = pacer
	}
}

// Server wraps the session Manager and exposes Walmart order history over MCP.
type Server struct {
	accounts          *accounts.Manager
	cache             *cache.Store
	pacer             *Pacer
	logger            *slog.Logger
	version           string
	verifyUploadToken func(string) bool
	cookieSaver       CookieSaver
}

// New constructs a Server bound to the given accounts Manager.
func New(mgr *accounts.Manager, logger *slog.Logger, version string, opts ...Option) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if version == "" {
		version = "dev"
	}
	var cacheDir string
	if mgr != nil && mgr.SessionDir() != "" {
		cacheDir = filepath.Join(mgr.SessionDir(), "cache")
	}
	s := &Server{
		accounts:    mgr,
		cache:       cache.New(cacheDir),
		logger:      logger,
		version:     version,
		cookieSaver: defaultCookieSaver{},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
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
	s.registerSessionEndpoints(mux)
	return mux
}

func (s *Server) instructions() string {
	base := `Reads the user's own walmart.com order history (in-store, delivery, and pickup).
Use list_orders or search_orders to find orders, get_order for item-level prices/tax/tips/refunds, and get_order_ledger for actual posted credit-card charges (especially when an order was split into multiple bank charges or modified).
IMPORTANT to avoid Walmart bot blocks: always pass is_in_store (true for IN_STORE, false for DELIVERY/PICKUP/GLASS) and group_id from list_orders when calling get_order — omitting is_in_store doubles requests to Walmart.
Requests to Walmart are rate-limited (4s between order calls, 12s between ledger calls). Completed orders and ledgers are cached locally on disk, so if Walmart returns HTTP 412 mid-audit, ask the user to click MCP Session Sync and resume — already-fetched orders will return immediately from cache.`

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
	}, s.handleListOrders)
}

func (s *Server) handleListOrders(ctx context.Context, _ *mcp.CallToolRequest, in listOrdersInput) (*mcp.CallToolResult, listOrdersOutput, error) {
	req, maxPages, err := buildHistoryRequest(in)
	if err != nil {
		return nil, listOrdersOutput{}, err
	}

	var out listOrdersOutput
	err = s.accounts.WithClient(in.Account, func(account string, client accounts.WalmartAPI) error {
		if waitErr := s.pacer.Wait(ctx); waitErr != nil {
			return waitErr
		}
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
}

func buildHistoryRequest(in listOrdersInput) (walmart.PurchaseHistoryRequest, int, error) {
	limit, err := validateBound("limit", cmp.Or(in.Limit, defaultListLimit), maxListLimit)
	if err != nil {
		return walmart.PurchaseHistoryRequest{}, 0, err
	}
	maxPages, err := validateBound("max_pages", cmp.Or(in.MaxPages, defaultMaxPages), maxPagesLimit)
	if err != nil {
		return walmart.PurchaseHistoryRequest{}, 0, err
	}

	req := walmart.PurchaseHistoryRequest{Limit: limit}
	if req.Type, err = normalizeOrderType(in.OrderType); err != nil {
		return walmart.PurchaseHistoryRequest{}, 0, err
	}
	if err := applyDateRange(&req, in.Since, in.Until); err != nil {
		return walmart.PurchaseHistoryRequest{}, 0, err
	}
	return req, maxPages, nil
}

func validateBound(name string, value, max int) (int, error) {
	if value < 1 || value > max {
		return 0, fmt.Errorf("%s must be between 1 and %d, got %d", name, max, value)
	}
	return value, nil
}

func normalizeOrderType(raw string) (*string, error) {
	kind := strings.TrimSpace(strings.ToLower(raw))
	if kind == "" || kind == "all" {
		return nil, nil
	}
	normalized, ok := validTypes[kind]
	if !ok {
		return nil, fmt.Errorf("order_type must be all, IN_STORE, DELIVERY, or PICKUP (got %q)", raw)
	}
	return &normalized, nil
}

func applyDateRange(req *walmart.PurchaseHistoryRequest, since, until string) error {
	if since != "" {
		t, err := parseLocalDate("since", since)
		if err != nil {
			return err
		}
		ts := t.Unix()
		req.MinTimestamp = &ts
	}
	if until != "" {
		t, err := parseLocalDate("until", until)
		if err != nil {
			return err
		}
		// Inclusive end of the specified local day.
		ts := t.AddDate(0, 0, 1).Unix() - 1
		req.MaxTimestamp = &ts
	}
	return nil
}

func parseLocalDate(field, raw string) (time.Time, error) {
	t, err := time.ParseInLocation(dateLayout, raw, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid %s date %q (want YYYY-MM-DD)", field, raw)
	}
	return t, nil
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
	}, s.handleSearchOrders)
}

func (s *Server) handleSearchOrders(ctx context.Context, _ *mcp.CallToolRequest, in searchOrdersInput) (*mcp.CallToolResult, searchOrdersOutput, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return nil, searchOrdersOutput{}, errors.New("query is required")
	}
	limit, err := validateBound("limit", cmp.Or(in.Limit, defaultListLimit), maxListLimit)
	if err != nil {
		return nil, searchOrdersOutput{}, err
	}

	var out searchOrdersOutput
	err = s.accounts.WithClient(in.Account, func(account string, client accounts.WalmartAPI) error {
		if waitErr := s.pacer.Wait(ctx); waitErr != nil {
			return waitErr
		}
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
}

type getOrderInput struct {
	Account   string `json:"account,omitempty" jsonschema:"which saved Walmart account to use; omit for the default"`
	OrderID   string `json:"order_id" jsonschema:"Walmart order ID from list_orders or search_orders"`
	GroupID   string `json:"group_id,omitempty" jsonschema:"optional groupId from list_orders; defaults to 0"`
	IsInStore *bool  `json:"is_in_store,omitempty" jsonschema:"true for IN_STORE receipts, false for DELIVERY/PICKUP/GLASS; always pass from list_orders when known to halve requests to Walmart"`
	Refresh   bool   `json:"refresh,omitempty" jsonschema:"set true to bypass the local cache and re-fetch from Walmart"`
}

type getOrderOutput struct {
	Account       string              `json:"account"`
	Cached        bool                `json:"cached"`
	Order         *walmart.Order      `json:"order"`
	RefundedItems []walmart.OrderItem `json:"refunded_items,omitempty"`
}

func (s *Server) registerGetOrder(srv *mcp.Server, annotations *mcp.ToolAnnotations) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_order",
		Title:       "Get a Walmart order",
		Description: "Gets full details for one Walmart order: items with prices and quantities, subtotal, tax, driver tip, total with tip, refunded items, store info, and payment methods. Results are cached locally on disk.",
		Annotations: annotations,
	}, s.handleGetOrder)
}

func (s *Server) handleGetOrder(ctx context.Context, _ *mcp.CallToolRequest, in getOrderInput) (*mcp.CallToolResult, getOrderOutput, error) {
	orderID := strings.TrimSpace(in.OrderID)
	if orderID == "" {
		return nil, getOrderOutput{}, errors.New("order_id is required")
	}

	resolvedAccount, _ := s.resolveCacheAccount(in.Account)
	if !in.Refresh && resolvedAccount != "" {
		if cachedOrder, ok := cache.Get[*walmart.Order](s.cache, resolvedAccount, "order", orderID, time.Now()); ok && cachedOrder != nil {
			return nil, getOrderOutput{
				Account:       resolvedAccount,
				Cached:        true,
				Order:         cachedOrder,
				RefundedItems: cachedOrder.GetRefundedItems(),
			}, nil
		}
	}

	var out getOrderOutput
	err := s.accounts.WithClient(in.Account, func(account string, client accounts.WalmartAPI) error {
		if waitErr := s.pacer.Wait(ctx); waitErr != nil {
			return waitErr
		}
		order, fetchErr := fetchOrder(ctx, client, orderID, in.GroupID, in.IsInStore)
		if fetchErr != nil {
			return fetchErr
		}
		now := time.Now()
		ttl := cache.TTLForOrderDate(order.OrderDate, now)
		if cacheErr := cache.Put(s.cache, account, "order", orderID, order, ttl, now); cacheErr != nil {
			s.logger.Debug("failed to cache order", "order_id", orderID, "error", cacheErr)
		}
		out = getOrderOutput{
			Account:       account,
			Cached:        false,
			Order:         order,
			RefundedItems: order.GetRefundedItems(),
		}
		return nil
	})
	if err != nil {
		return nil, getOrderOutput{}, formatToolError(err)
	}
	return nil, out, nil
}

func fetchOrder(ctx context.Context, client accounts.WalmartAPI, orderID, groupID string, isInStore *bool) (*walmart.Order, error) {
	if isInStore != nil {
		resolvedGroup := cmp.Or(strings.TrimSpace(groupID), "0")
		return client.GetOrderWithGroup(ctx, orderID, resolvedGroup, *isInStore)
	}
	return client.GetOrderAutoDetect(ctx, orderID)
}

type getOrderLedgerInput struct {
	Account string `json:"account,omitempty" jsonschema:"which saved Walmart account to use; omit for the default"`
	OrderID string `json:"order_id" jsonschema:"Walmart order ID from list_orders or search_orders"`
	Refresh bool   `json:"refresh,omitempty" jsonschema:"set true to bypass the local cache and re-fetch from Walmart"`
}

type getOrderLedgerOutput struct {
	Account string               `json:"account"`
	Cached  bool                 `json:"cached"`
	Ledger  *walmart.OrderLedger `json:"ledger"`
}

func (s *Server) registerGetOrderLedger(srv *mcp.Server, annotations *mcp.ToolAnnotations) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_order_ledger",
		Title:       "Get Walmart order payment ledger",
		Description: "Gets the finalized payment charges for a Walmart order (individual split credit card charges, charge dates, card last 4 digits, tip charges, and Walmart Cash) for matching bank transactions. Results are cached locally on disk.",
		Annotations: annotations,
	}, s.handleGetOrderLedger)
}

func (s *Server) handleGetOrderLedger(ctx context.Context, _ *mcp.CallToolRequest, in getOrderLedgerInput) (*mcp.CallToolResult, getOrderLedgerOutput, error) {
	orderID := strings.TrimSpace(in.OrderID)
	if orderID == "" {
		return nil, getOrderLedgerOutput{}, errors.New("order_id is required")
	}

	resolvedAccount, _ := s.resolveCacheAccount(in.Account)
	if !in.Refresh && resolvedAccount != "" {
		if cachedLedger, ok := cache.Get[*walmart.OrderLedger](s.cache, resolvedAccount, "ledger", orderID, time.Now()); ok && cachedLedger != nil {
			return nil, getOrderLedgerOutput{
				Account: resolvedAccount,
				Cached:  true,
				Ledger:  cachedLedger,
			}, nil
		}
	}

	var out getOrderLedgerOutput
	err := s.accounts.WithClient(in.Account, func(account string, client accounts.WalmartAPI) error {
		if waitErr := s.pacer.Wait(ctx); waitErr != nil {
			return waitErr
		}
		ledger, fetchErr := client.GetOrderLedger(ctx, orderID)
		if fetchErr != nil {
			return fetchErr
		}
		now := time.Now()
		// Finalized ledgers with charges are cached for 1 hour (or indefinitely once settled).
		if cacheErr := cache.Put(s.cache, account, "ledger", orderID, ledger, cache.RecentOrderTTL, now); cacheErr != nil {
			s.logger.Debug("failed to cache ledger", "order_id", orderID, "error", cacheErr)
		}
		out = getOrderLedgerOutput{Account: account, Cached: false, Ledger: ledger}
		return nil
	})
	if err != nil {
		return nil, getOrderLedgerOutput{}, formatToolError(err)
	}
	return nil, out, nil
}

func (s *Server) resolveCacheAccount(requested string) (string, bool) {
	if requested != "" {
		return requested, true
	}
	_, def, err := s.accounts.Discover()
	if err != nil || def == "" {
		return "", false
	}
	return def, true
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
	}, s.handleLoginStatus)
}

func (s *Server) handleLoginStatus(_ context.Context, _ *mcp.CallToolRequest, in loginStatusInput) (*mcp.CallToolResult, loginStatusOutput, error) {
	statuses, names, err := s.collectStatuses(in.Account)
	if err != nil {
		return nil, loginStatusOutput{}, err
	}
	out := loginStatusOutput{Logins: statuses}
	if in.Account != "" && len(out.Logins) == 0 {
		return nil, out, s.missingAccountError(in.Account, names)
	}
	return nil, out, nil
}

func (s *Server) collectStatuses(filterAccount string) ([]accounts.SessionStatus, []string, error) {
	names, _, err := s.accounts.Discover()
	if err != nil {
		return nil, nil, err
	}

	now := time.Now()
	statuses := make([]accounts.SessionStatus, 0, len(names))
	for _, name := range names {
		if filterAccount != "" && filterAccount != name {
			continue
		}
		path, err := s.accounts.PathFor(name)
		if err != nil {
			return nil, names, err
		}
		st, err := accounts.ReadStatus(name, path, now)
		if err != nil {
			return nil, names, err
		}
		statuses = append(statuses, st)
	}
	return statuses, names, nil
}

func (s *Server) missingAccountError(requested string, available []string) error {
	if len(available) == 0 {
		return fmt.Errorf("%w in %s (save one with: walmart-mcp set-session)", accounts.ErrNoSessions, s.accounts.SessionDir())
	}
	return fmt.Errorf("no saved Walmart session %q (have: %s)", requested, strings.Join(available, ", "))
}

func formatToolError(err error) error {
	msg := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, accounts.ErrNoSessions):
		return err
	case isBotBlockError(err, msg):
		return fmt.Errorf("%w. Walmart's bot protection blocked this session; open walmart.com in your browser and click the MCP Session Sync extension (or run 'walmart-mcp set-session') to refresh, then retry", err)
	case strings.Contains(msg, "access denied") || strings.Contains(msg, "cookies expired") || strings.Contains(msg, "cookies might be stale"):
		return fmt.Errorf("%w. The saved Walmart session has expired; open walmart.com in your browser and click the MCP Session Sync extension (or run 'walmart-mcp set-session') to refresh, then retry", err)
	case strings.Contains(msg, "rate limited"):
		return fmt.Errorf("%w. Walmart rate-limited this request; wait before retrying", err)
	default:
		return err
	}
}

func isBotBlockError(err error, lowerMsg string) bool {
	return errors.Is(err, walmart.ErrBotChallenge) ||
		strings.Contains(lowerMsg, "http 412") ||
		strings.Contains(lowerMsg, "http 456") ||
		strings.Contains(lowerMsg, "pxu6b0qd2s") ||
		strings.Contains(lowerMsg, "/blocked")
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
