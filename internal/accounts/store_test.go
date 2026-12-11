package accounts

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	walmart "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubAPI struct {
	id int
}

func (s *stubAPI) GetPurchaseHistory(context.Context, walmart.PurchaseHistoryRequest) (*walmart.PurchaseHistoryResponse, error) {
	return nil, nil
}
func (s *stubAPI) GetRecentOrders(context.Context, int) ([]walmart.OrderSummary, error) {
	return nil, nil
}
func (s *stubAPI) SearchOrders(context.Context, string, int) ([]walmart.OrderSummary, error) {
	return nil, nil
}
func (s *stubAPI) GetOrderAutoDetect(context.Context, string) (*walmart.Order, error) {
	return nil, nil
}
func (s *stubAPI) GetOrderWithGroup(context.Context, string, string, bool) (*walmart.Order, error) {
	return nil, nil
}
func (s *stubAPI) GetOrderLedger(context.Context, string) (*walmart.OrderLedger, error) {
	return nil, nil
}

func TestValidateAccountName(t *testing.T) {
	assert.NoError(t, ValidateAccountName("default"))
	assert.NoError(t, ValidateAccountName("jason"))
	assert.NoError(t, ValidateAccountName("spouse_2-home"))

	assert.Error(t, ValidateAccountName(""))
	assert.Error(t, ValidateAccountName("../etc"))
	assert.Error(t, ValidateAccountName("a/b"))
	assert.Error(t, ValidateAccountName("-leading-dash"))
}

func TestManagerDiscoverAndDefault(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies-spouse.json"), []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies-jason.json"), []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated.json"), []byte(`{}`), 0o600))

	mgr := NewManager(Config{SessionDir: dir, DefaultAccount: "jason"})
	names, def, err := mgr.Discover()
	require.NoError(t, err)
	assert.Equal(t, []string{"jason", "spouse"}, names)
	assert.Equal(t, "jason", def)

	mgrFallback := NewManager(Config{SessionDir: dir, DefaultAccount: "missing"})
	names, def, err = mgrFallback.Discover()
	require.NoError(t, err)
	assert.Equal(t, []string{"jason", "spouse"}, names)
	assert.Equal(t, "jason", def)
}

func TestManagerSingleSessionFileOverride(t *testing.T) {
	dir := t.TempDir()
	singlePath := filepath.Join(dir, "cookies-custom.json")

	mgr := NewManager(Config{SessionFile: singlePath})
	names, def, err := mgr.Discover()
	require.NoError(t, err)
	assert.Empty(t, names)
	assert.Empty(t, def)

	require.NoError(t, os.WriteFile(singlePath, []byte(`{}`), 0o600))
	names, def, err = mgr.Discover()
	require.NoError(t, err)
	assert.Equal(t, []string{"custom"}, names)
	assert.Equal(t, "custom", def)

	resolved, err := mgr.PathFor("anything")
	require.NoError(t, err)
	assert.Equal(t, singlePath, resolved)
}

func TestManagerHotReloadsOnExternalMtimeChange(t *testing.T) {
	dir := t.TempDir()
	cookiePath := filepath.Join(dir, "cookies-jason.json")
	require.NoError(t, os.WriteFile(cookiePath, []byte(`{}`), 0o600))

	created := 0
	mgr := NewManager(Config{
		SessionDir:     dir,
		DefaultAccount: "jason",
		Factory: func(string) (WalmartAPI, error) {
			created++
			return &stubAPI{id: created}, nil
		},
	})

	var firstID, secondID, thirdID int
	require.NoError(t, mgr.WithClient("", func(acc string, api WalmartAPI) error {
		assert.Equal(t, "jason", acc)
		firstID = api.(*stubAPI).id
		return nil
	}))
	require.NoError(t, mgr.WithClient("jason", func(_ string, api WalmartAPI) error {
		secondID = api.(*stubAPI).id
		return nil
	}))
	assert.Equal(t, 1, firstID)
	assert.Equal(t, 1, secondID, "should reuse cached client when file mtime is unchanged")

	future := time.Now().Add(5 * time.Second)
	require.NoError(t, os.Chtimes(cookiePath, future, future))

	require.NoError(t, mgr.WithClient("jason", func(_ string, api WalmartAPI) error {
		thirdID = api.(*stubAPI).id
		return nil
	}))
	assert.Equal(t, 2, thirdID, "should recreate client when cookie file mtime changes externally")
}

func TestManagerReusesClientWhenCallUpdatesCookieFile(t *testing.T) {
	dir := t.TempDir()
	cookiePath := filepath.Join(dir, "cookies-jason.json")
	require.NoError(t, os.WriteFile(cookiePath, []byte(`{}`), 0o600))

	created := 0
	mgr := NewManager(Config{
		SessionDir:     dir,
		DefaultAccount: "jason",
		Factory: func(string) (WalmartAPI, error) {
			created++
			return &stubAPI{id: created}, nil
		},
	})

	require.NoError(t, mgr.WithClient("jason", func(_ string, _ WalmartAPI) error {
		// Simulate walmart-client-go AutoSave touching the cookie file during a call.
		future := time.Now().Add(5 * time.Second)
		return os.Chtimes(cookiePath, future, future)
	}))

	var nextID int
	require.NoError(t, mgr.WithClient("jason", func(_ string, api WalmartAPI) error {
		nextID = api.(*stubAPI).id
		return nil
	}))
	assert.Equal(t, 1, nextID, "should not recreate client after an in-call AutoSave mtime bump")
}

func TestManagerReturnsErrNoSessionsWhenEmpty(t *testing.T) {
	mgr := NewManager(Config{SessionDir: t.TempDir()})
	err := mgr.WithClient("", func(string, WalmartAPI) error { return nil })
	assert.ErrorIs(t, err, ErrNoSessions)
}

func TestReadStatus(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cookies-jason.json")
	updated := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	payload := `{
		"cookies": {
			"CID": {"value": "secret-cid", "last_update": "2026-12-11T10:00:00Z", "essential": true},
			"SPID": {"value": "secret-spid", "last_update": "2026-12-11T10:00:00Z", "essential": true},
			"auth": {"value": "secret-auth", "last_update": "2026-12-11T10:00:00Z", "essential": true},
			"other": {"value": "x", "last_update": "2026-12-11T10:00:00Z", "essential": false}
		},
		"last_update": "2026-12-11T10:00:00Z",
		"request_profile": {
			"get_order_hash": "d0622497daef19150438d07c506739d451cad6749cf45c3b4db95f2f5a0a65c4"
		}
	}`
	require.NoError(t, os.WriteFile(path, []byte(payload), 0o600))

	st, err := ReadStatus("jason", path, updated.Add(2*time.Hour+30*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, "jason", st.Account)
	assert.Equal(t, 4, st.CookieCount)
	assert.True(t, st.HasGetOrderHash)
	assert.True(t, st.Ready)
	assert.Equal(t, 2.5, st.AgeHours)
	assert.True(t, st.EssentialCookies["CID"])
	assert.True(t, st.EssentialCookies["SPID"])
	assert.True(t, st.EssentialCookies["auth"])
	assert.False(t, st.EssentialCookies["customer"])
}

func TestSaveFromCurl(t *testing.T) {
	dir := t.TempDir()
	targetPath := filepath.Join(dir, "cookies-jason.json")
	curlInput := `curl 'https://www.walmart.com/orchestra/orders/graphql/getOrder/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef?variables=%7B%7D' \
  -H 'user-agent: Mozilla/5.0' \
  -b 'CID=abc; SPID=def; auth=ghi; customer=jkl'`

	res, err := SaveFromCurl(SaveRequest{
		CurlData:   []byte(curlInput),
		Account:    "jason",
		TargetPath: targetPath,
	})
	require.NoError(t, err)
	assert.True(t, res.Ready)
	assert.False(t, res.Verified)
	assert.True(t, res.HasGetOrderHash)
	assert.Equal(t, 4, res.CookieCount)

	info, err := os.Stat(targetPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestSaveFromCurlRejectsEmptyInput(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "cookies-jason.json")
	_, err := SaveFromCurl(SaveRequest{
		CurlData:   []byte("   \n\t "),
		Account:    "jason",
		TargetPath: targetPath,
	})
	assert.ErrorContains(t, err, "empty input")
}

func TestSaveFromCurlRejectsMissingRequiredCookies(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "cookies-jason.json")
	_, err := SaveFromCurl(SaveRequest{
		CurlData:   []byte(`curl 'https://www.walmart.com/orders' -b 'CID=abc'`),
		Account:    "jason",
		TargetPath: targetPath,
	})
	assert.ErrorContains(t, err, "missing required")
}

func TestSaveFromCookies(t *testing.T) {
	dir := t.TempDir()
	targetPath := filepath.Join(dir, "cookies-spouse.json")

	res, err := SaveFromCookies(CookieSaveRequest{
		Account:    "spouse",
		TargetPath: targetPath,
		UserAgent:  "Mozilla/5.0 Firefox/135.0",
		Cookies: map[string]string{
			"CID":      "cid-val",
			"SPID":     "spid-val",
			"auth":     "auth-val",
			"customer": "cust-val",
			"_px3":     "px-val",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "spouse", res.Account)
	assert.True(t, res.Ready)
	assert.Equal(t, 5, res.CookieCount)
	assert.True(t, res.EssentialCookies["customer"])

	info, err := os.Stat(targetPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestSaveFromCookiesRejectsMissingRequiredCookie(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "cookies-jason.json")
	_, err := SaveFromCookies(CookieSaveRequest{
		Account:    "jason",
		TargetPath: targetPath,
		Cookies:    map[string]string{"CID": "only-cid"},
	})
	assert.ErrorContains(t, err, "missing required")
}
