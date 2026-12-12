package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	walmart "github.com/eshaffer321/walmart-client-go/v2"
)

const (
	cookieFilePrefix = "cookies-"
	cookieFileSuffix = ".json"

	defaultRateLimit       = 1 * time.Second
	defaultLedgerRateLimit = 12 * time.Second

	dirPermissions  = 0o700
	filePermissions = 0o600
	tenthsPrecision = 10
)

var (
	// ErrNoSessions indicates no saved Walmart session files were found.
	ErrNoSessions = errors.New("no saved Walmart sessions")
	// ErrInvalidSession indicates malformed or incomplete session input.
	ErrInvalidSession = errors.New("invalid Walmart session")
	// ErrSessionRejected indicates Walmart rejected the session during live verification.
	ErrSessionRejected = errors.New("walmart refused session")

	accountNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	requiredCookies    = []string{"CID", "SPID", "auth"}
	trackedCookies     = []string{"CID", "SPID", "auth", "customer"}
)

// WalmartAPI is the subset of walmart.WalmartClient used by the MCP server and CLI.
type WalmartAPI interface {
	GetPurchaseHistory(ctx context.Context, req walmart.PurchaseHistoryRequest) (*walmart.PurchaseHistoryResponse, error)
	GetRecentOrders(ctx context.Context, limit int) ([]walmart.OrderSummary, error)
	SearchOrders(ctx context.Context, searchTerm string, limit int) ([]walmart.OrderSummary, error)
	GetOrderAutoDetect(ctx context.Context, orderID string) (*walmart.Order, error)
	GetOrderWithGroup(ctx context.Context, orderID, groupID string, isInStore bool) (*walmart.Order, error)
	GetOrderLedger(ctx context.Context, orderID string) (*walmart.OrderLedger, error)
}

// ClientFactory constructs a WalmartAPI bound to a specific cookie file.
type ClientFactory func(cookieFile string) (WalmartAPI, error)

// DefaultClientFactory returns a ClientFactory backed by walmart-client-go.
func DefaultClientFactory(logger *slog.Logger) ClientFactory {
	return func(cookieFile string) (WalmartAPI, error) {
		return walmart.NewWalmartClient(walmart.ClientConfig{
			CookieFile:      cookieFile,
			RateLimit:       defaultRateLimit,
			LedgerRateLimit: defaultLedgerRateLimit,
			AutoSave:        true,
			Logger:          logger,
		})
	}
}

// ValidateAccountName rejects empty or unsafe account names to prevent path traversal.
func ValidateAccountName(name string) error {
	if !accountNamePattern.MatchString(name) {
		return fmt.Errorf("invalid account name %q: must match %s", name, accountNamePattern.String())
	}
	return nil
}

// SessionPath returns the cookie file path for the named account inside dir.
func SessionPath(dir, account string) (string, error) {
	if err := ValidateAccountName(account); err != nil {
		return "", err
	}
	if dir == "" {
		return "", errors.New("session directory is not configured")
	}
	return filepath.Join(dir, cookieFilePrefix+account+cookieFileSuffix), nil
}

// AccountNameFromPath extracts the logical account name from a cookie file path.
func AccountNameFromPath(path string) string {
	base := filepath.Base(path)
	trimmed := strings.TrimSuffix(strings.TrimPrefix(base, cookieFilePrefix), cookieFileSuffix)
	if trimmed == "" || trimmed == base {
		return "default"
	}
	return trimmed
}

type cachedClient struct {
	client  WalmartAPI
	modTime time.Time
}

// Manager discovers saved Walmart sessions, hot-reloads them when updated on disk,
// and serializes calls so walmart-client-go's rate limiters remain concurrency-safe.
type Manager struct {
	sessionDir     string
	sessionFile    string
	defaultAccount string
	factory        ClientFactory

	mu      sync.Mutex
	clients map[string]*cachedClient
}

// Config configures a session Manager.
type Config struct {
	SessionDir     string
	SessionFile    string
	DefaultAccount string
	Factory        ClientFactory
}

// NewManager creates a Manager with the provided configuration.
func NewManager(cfg Config) *Manager {
	def := cfg.DefaultAccount
	if def == "" {
		def = "default"
	}
	return &Manager{
		sessionDir:     cfg.SessionDir,
		sessionFile:    cfg.SessionFile,
		defaultAccount: def,
		factory:        cfg.Factory,
		clients:        make(map[string]*cachedClient),
	}
}

// SessionDir returns the configured session directory.
func (m *Manager) SessionDir() string {
	return m.sessionDir
}

// Discover returns all saved account names (sorted) and the default account name.
func (m *Manager) Discover() ([]string, string, error) {
	if m.sessionFile != "" {
		return m.discoverSingleFile()
	}
	if m.sessionDir == "" {
		return nil, "", nil
	}

	names, err := discoverDirectoryAccounts(m.sessionDir)
	if err != nil || len(names) == 0 {
		return nil, "", err
	}
	return names, m.selectDefaultAccount(names), nil
}

func (m *Manager) discoverSingleFile() ([]string, string, error) {
	if _, err := os.Stat(m.sessionFile); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", nil
		}
		return nil, "", err
	}
	name := AccountNameFromPath(m.sessionFile)
	return []string{name}, name, nil
}

func discoverDirectoryAccounts(dir string) ([]string, error) {
	pattern := filepath.Join(dir, cookieFilePrefix+"*"+cookieFileSuffix)
	files, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(files))
	for _, f := range files {
		name := AccountNameFromPath(f)
		if ValidateAccountName(name) == nil {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

func (m *Manager) selectDefaultAccount(names []string) string {
	if slices.Contains(names, m.defaultAccount) {
		return m.defaultAccount
	}
	return names[0]
}

// PathFor resolves the cookie file path for a specific account name.
func (m *Manager) PathFor(account string) (string, error) {
	if m.sessionFile != "" {
		return m.sessionFile, nil
	}
	if account == "" {
		account = m.defaultAccount
	}
	return SessionPath(m.sessionDir, account)
}

// Invalidate evicts the cached client for account so the next call reloads from disk.
func (m *Manager) Invalidate(account string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.clients, account)
}

// WithClient resolves the requested account (or default when empty), hot-reloads the
// client if its cookie file changed on disk, and invokes fn under the manager lock.
func (m *Manager) WithClient(account string, fn func(resolvedAccount string, client WalmartAPI) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	resolved, path, err := m.resolveAccountLocked(account)
	if err != nil {
		return err
	}

	entry, err := m.loadOrReuseLocked(resolved, path)
	if err != nil {
		return err
	}

	callErr := fn(resolved, entry.client)

	// Record the post-call mtime so walmart-client-go's own cookie saves do not
	// trigger an unnecessary client recreation on the next request.
	if info, statErr := os.Stat(path); statErr == nil {
		entry.modTime = info.ModTime()
	}

	return callErr
}

func (m *Manager) resolveAccountLocked(requested string) (string, string, error) {
	names, def, err := m.Discover()
	if err != nil {
		return "", "", err
	}
	if len(names) == 0 {
		return "", "", fmt.Errorf("%w in %s (save one with: walmart-mcp set-session)", ErrNoSessions, m.sessionDir)
	}
	name := requested
	if name == "" {
		name = def
	}
	if !slices.Contains(names, name) {
		return "", "", fmt.Errorf("no saved Walmart session %q (have: %s)", name, strings.Join(names, ", "))
	}
	path, err := m.PathFor(name)
	if err != nil {
		return "", "", err
	}
	return name, path, nil
}

func (m *Manager) loadOrReuseLocked(name, path string) (*cachedClient, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat session file %s: %w", path, err)
	}

	existing := m.clients[name]
	if existing != nil && existing.modTime.Equal(info.ModTime()) {
		return existing, nil
	}

	client, err := m.factory(path)
	if err != nil {
		return nil, fmt.Errorf("initialize walmart client for %q: %w", name, err)
	}

	entry := &cachedClient{client: client, modTime: info.ModTime()}
	m.clients[name] = entry
	return entry, nil
}

// SessionStatus describes a saved Walmart cookie file without exposing secret values.
type SessionStatus struct {
	Account          string          `json:"account" jsonschema:"name of the saved Walmart account"`
	SessionFile      string          `json:"session_file" jsonschema:"path to the cookie file"`
	CookieCount      int             `json:"cookie_count" jsonschema:"total cookies stored"`
	LastUpdate       string          `json:"last_update,omitempty" jsonschema:"RFC3339 timestamp of the last cookie update"`
	AgeHours         float64         `json:"age_hours" jsonschema:"hours since the last cookie update"`
	HasGetOrderHash  bool            `json:"has_get_order_hash" jsonschema:"whether a live getOrder GraphQL hash was captured"`
	EssentialCookies map[string]bool `json:"essential_cookies" jsonschema:"presence of required Walmart session cookies"`
	Ready            bool            `json:"ready" jsonschema:"true when all required cookies (CID, SPID, auth) are present"`
}

// rawCookieFile mirrors walmart-client-go's persisted cookies.json structure for
// read-only metadata inspection without leaking cookie values.
type rawCookieFile struct {
	Cookies map[string]struct {
		LastUpdate time.Time `json:"last_update"`
		Essential  bool      `json:"essential"`
	} `json:"cookies"`
	LastUpdate     time.Time `json:"last_update"`
	RequestProfile struct {
		GetOrderHash string `json:"get_order_hash"`
	} `json:"request_profile"`
}

// ReadStatus inspects a saved cookie file locally without contacting Walmart.
func ReadStatus(account, path string, now time.Time) (SessionStatus, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return SessionStatus{}, fmt.Errorf("read session file: %w", err)
	}

	var raw rawCookieFile
	if err := json.Unmarshal(data, &raw); err != nil {
		return SessionStatus{}, fmt.Errorf("parse session file %s: %w", path, err)
	}

	essential := extractEssentialCookies(raw.Cookies)
	status := SessionStatus{
		Account:          account,
		SessionFile:      path,
		CookieCount:      len(raw.Cookies),
		HasGetOrderHash:  raw.RequestProfile.GetOrderHash != "",
		EssentialCookies: essential,
		Ready:            hasAllRequiredCookies(essential),
	}
	if !raw.LastUpdate.IsZero() {
		status.LastUpdate = raw.LastUpdate.Local().Format(time.RFC3339)
		status.AgeHours = roundTenth(now.Sub(raw.LastUpdate).Hours())
	}
	return status, nil
}

func extractEssentialCookies[V any](cookies map[string]V) map[string]bool {
	present := make(map[string]bool, len(trackedCookies))
	for _, name := range trackedCookies {
		_, ok := cookies[name]
		present[name] = ok
	}
	return present
}

func hasAllRequiredCookies(present map[string]bool) bool {
	for _, name := range requiredCookies {
		if !present[name] {
			return false
		}
	}
	return true
}

func roundTenth(v float64) float64 {
	if v < 0 {
		return 0
	}
	return math.Round(v*tenthsPrecision) / tenthsPrecision
}

// SaveRequest holds parameters for saving a browser cURL capture to a cookie file.
type SaveRequest struct {
	CurlData   []byte
	Account    string
	TargetPath string
	Logger     *slog.Logger
}

// SaveResult summarizes a saved Walmart session after set-session succeeds.
type SaveResult struct {
	SessionStatus
	Verified           bool `json:"verified"`
	RecentOrdersSample int  `json:"recent_orders_sample,omitempty"`
}

// SaveFromCurl parses a DevTools cURL capture and atomically writes it to TargetPath
// without contacting Walmart.
func SaveFromCurl(req SaveRequest) (SaveResult, error) {
	stagingPath, _, cleanup, err := stageSessionFromCurl(req)
	if err != nil {
		return SaveResult{}, err
	}
	defer cleanup()

	return finalizeSession(stagingPath, req.Account, req.TargetPath, false, 0)
}

// SaveAndVerifyFromCurl parses a DevTools cURL capture, verifies it against Walmart
// by fetching a recent order, and atomically writes it to TargetPath.
func SaveAndVerifyFromCurl(ctx context.Context, req SaveRequest) (SaveResult, error) {
	stagingPath, client, cleanup, err := stageSessionFromCurl(req)
	if err != nil {
		return SaveResult{}, err
	}
	defer cleanup()

	orders, err := client.GetRecentOrders(ctx, 1)
	if err != nil {
		return SaveResult{}, fmt.Errorf("not saved, Walmart refused the session: %w", err)
	}

	return finalizeSession(stagingPath, req.Account, req.TargetPath, true, len(orders))
}

func stageSessionFromCurl(req SaveRequest) (string, *walmart.WalmartClient, func(), error) {
	if len(strings.TrimSpace(string(req.CurlData))) == 0 {
		return "", nil, nil, errors.New("empty input: pipe a DevTools 'Copy as cURL' command on stdin")
	}

	dir := filepath.Dir(req.TargetPath)
	if err := os.MkdirAll(dir, dirPermissions); err != nil {
		return "", nil, nil, fmt.Errorf("create session directory %s: %w", dir, err)
	}

	curlTmp, err := writePrivateTempFile(os.TempDir(), "walmart-curl-*", req.CurlData)
	if err != nil {
		return "", nil, nil, fmt.Errorf("stage curl input: %w", err)
	}
	defer func() { _ = os.Remove(curlTmp) }()

	stagingPath, err := createStagingFile(dir)
	if err != nil {
		return "", nil, nil, err
	}
	cleanup := func() { _ = os.Remove(stagingPath) }

	client, err := walmart.NewWalmartClient(walmart.ClientConfig{
		CookieFile: stagingPath,
		RateLimit:  defaultRateLimit,
		AutoSave:   true,
		Logger:     req.Logger,
	})
	if err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("create walmart client: %w", err)
	}

	if err := client.InitializeFromCurl(curlTmp); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("parse cURL capture: %w", err)
	}

	return stagingPath, client, cleanup, nil
}

func createStagingFile(dir string) (string, error) {
	f, err := os.CreateTemp(dir, ".cookies-staging-*.json")
	if err != nil {
		return "", fmt.Errorf("create staging cookie file: %w", err)
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("close staging cookie file: %w", err)
	}
	return name, nil
}

func finalizeSession(stagingPath, account, targetPath string, verified bool, sampleCount int) (SaveResult, error) {
	if err := os.Chmod(stagingPath, filePermissions); err != nil {
		return SaveResult{}, fmt.Errorf("chmod staging cookie file: %w", err)
	}
	if err := os.Rename(stagingPath, targetPath); err != nil {
		return SaveResult{}, fmt.Errorf("commit session file %s: %w", targetPath, err)
	}

	status, err := ReadStatus(account, targetPath, time.Now())
	if err != nil {
		return SaveResult{}, err
	}
	return SaveResult{
		SessionStatus:      status,
		Verified:           verified,
		RecentOrdersSample: sampleCount,
	}, nil
}

// CookieSaveRequest holds a structured browser cookie snapshot uploaded by a client
// such as the browser extension.
type CookieSaveRequest struct {
	Cookies      map[string]string
	UserAgent    string
	GetOrderHash string
	Account      string
	TargetPath   string
	Logger       *slog.Logger
}

type persistedCookie struct {
	Value      string    `json:"value"`
	LastUpdate time.Time `json:"last_update"`
	Source     string    `json:"source"`
	Essential  bool      `json:"essential"`
}

type persistedRequestProfile struct {
	GetOrderHash string            `json:"get_order_hash,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
}

type persistedCookieFile struct {
	Cookies        map[string]persistedCookie `json:"cookies"`
	LastUpdate     time.Time                  `json:"last_update"`
	RequestProfile *persistedRequestProfile   `json:"request_profile,omitempty"`
}

// SaveFromCookies validates a browser cookie snapshot and atomically writes it to
// TargetPath without contacting Walmart.
func SaveFromCookies(req CookieSaveRequest) (SaveResult, error) {
	stagingPath, cleanup, err := stageSessionFromCookies(req)
	if err != nil {
		return SaveResult{}, err
	}
	defer cleanup()

	return finalizeSession(stagingPath, req.Account, req.TargetPath, false, 0)
}

// SaveAndVerifyFromCookies validates a browser cookie snapshot, verifies it against
// Walmart with a lightweight history call, and atomically writes it to TargetPath.
func SaveAndVerifyFromCookies(ctx context.Context, req CookieSaveRequest) (SaveResult, error) {
	stagingPath, cleanup, err := stageSessionFromCookies(req)
	if err != nil {
		return SaveResult{}, err
	}
	defer cleanup()

	client, err := walmart.NewWalmartClient(walmart.ClientConfig{
		CookieFile: stagingPath,
		RateLimit:  defaultRateLimit,
		AutoSave:   true,
		Logger:     req.Logger,
	})
	if err != nil {
		return SaveResult{}, fmt.Errorf("create walmart client: %w", err)
	}

	orders, err := client.GetRecentOrders(ctx, 1)
	if err != nil {
		return SaveResult{}, fmt.Errorf("not saved, %w: %w", ErrSessionRejected, err)
	}

	return finalizeSession(stagingPath, req.Account, req.TargetPath, true, len(orders))
}

func stageSessionFromCookies(req CookieSaveRequest) (string, func(), error) {
	if err := ValidateAccountName(req.Account); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrInvalidSession, err)
	}
	if len(req.Cookies) == 0 {
		return "", nil, fmt.Errorf("%w: cookie snapshot is empty", ErrInvalidSession)
	}
	for _, name := range requiredCookies {
		if strings.TrimSpace(req.Cookies[name]) == "" {
			return "", nil, fmt.Errorf("%w: missing required %s cookie", ErrInvalidSession, name)
		}
	}

	dir := filepath.Dir(req.TargetPath)
	if err := os.MkdirAll(dir, dirPermissions); err != nil {
		return "", nil, fmt.Errorf("create session directory %s: %w", dir, err)
	}

	payload, err := marshalPersistedCookieFile(req, time.Now().UTC())
	if err != nil {
		return "", nil, err
	}

	stagingPath, err := writePrivateTempFile(dir, ".cookies-staging-*.json", payload)
	if err != nil {
		return "", nil, fmt.Errorf("write staging cookie file: %w", err)
	}
	cleanup := func() { _ = os.Remove(stagingPath) }
	return stagingPath, cleanup, nil
}

func marshalPersistedCookieFile(req CookieSaveRequest, now time.Time) ([]byte, error) {
	cookiesMap := make(map[string]persistedCookie, len(req.Cookies))
	for name, value := range req.Cookies {
		if strings.TrimSpace(name) == "" {
			continue
		}
		cookiesMap[name] = persistedCookie{
			Value:      value,
			LastUpdate: now,
			Source:     "extension",
			Essential:  slices.Contains(trackedCookies, name),
		}
	}

	var profile *persistedRequestProfile
	headers := map[string]string{}
	if ua := strings.TrimSpace(req.UserAgent); ua != "" {
		headers["user-agent"] = ua
	}
	hash := strings.TrimSpace(req.GetOrderHash)
	if hash != "" || len(headers) > 0 {
		profile = &persistedRequestProfile{
			GetOrderHash: hash,
			Headers:      headers,
		}
	}

	return json.MarshalIndent(persistedCookieFile{
		Cookies:        cookiesMap,
		LastUpdate:     now,
		RequestProfile: profile,
	}, "", "  ")
}

func writePrivateTempFile(dir, pattern string, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Chmod(filePermissions); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}
