package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	walmart "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/jasonwaters/walmart-mcp/internal/accounts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

type stubCookieSaver struct {
	verifyCalled bool
	saveCalled   bool
	err          error
}

func (s *stubCookieSaver) Save(req accounts.CookieSaveRequest) (accounts.SaveResult, error) {
	s.saveCalled = true
	if s.err != nil {
		return accounts.SaveResult{}, s.err
	}
	return accounts.SaveFromCookies(req)
}

func (s *stubCookieSaver) SaveAndVerify(_ context.Context, req accounts.CookieSaveRequest) (accounts.SaveResult, error) {
	s.verifyCalled = true
	if s.err != nil {
		return accounts.SaveResult{}, s.err
	}
	res, err := accounts.SaveFromCookies(req)
	if err != nil {
		return res, err
	}
	res.Verified = true
	res.RecentOrdersSample = 1
	return res, nil
}

func TestSessionEndpointsDisabledWithoutToken(t *testing.T) {
	mgr := accounts.NewManager(accounts.Config{SessionDir: t.TempDir()})
	srv := New(mgr, nil, "test")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(`{}`))
	srv.NewHTTPHandler().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSessionUploadAuthAndSuccess(t *testing.T) {
	dir := t.TempDir()
	mgr := accounts.NewManager(accounts.Config{SessionDir: dir})
	saver := &stubCookieSaver{}
	srv := New(mgr, nil, "test", WithSessionUploadToken("secret-token"), WithCookieSaver(saver))
	handler := srv.NewHTTPHandler()

	t.Run("rejects_missing_auth", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(`{}`))
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("rejects_wrong_token", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer wrong-token")
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("uploads_and_verifies_cookies", func(t *testing.T) {
		body := `{
			"account": "jason",
			"user_agent": "Mozilla/5.0 Firefox/135.0",
			"cookies": {"CID": "a", "SPID": "b", "auth": "c", "_px3": "d"}
		}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret-token")
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.True(t, saver.verifyCalled)

		var res accounts.SaveResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.Equal(t, "jason", res.Account)
		assert.True(t, res.Verified)
		assert.Equal(t, 4, res.CookieCount)
	})

	t.Run("status_endpoint_lists_saved_accounts", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/session/status", nil)
		req.Header.Set("Authorization", "Bearer secret-token")
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var out struct {
			Accounts []accounts.SessionStatus `json:"accounts"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		require.Len(t, out.Accounts, 1)
		assert.Equal(t, "jason", out.Accounts[0].Account)
	})
}

func TestSessionUploadErrorCases(t *testing.T) {
	mgr := accounts.NewManager(accounts.Config{SessionDir: t.TempDir()})

	t.Run("rejects_invalid_account_name", func(t *testing.T) {
		srv := New(mgr, nil, "test", WithSessionUploadToken("tok"), WithCookieSaver(&stubCookieSaver{}))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(`{"account":"../bad","cookies":{"CID":"a","SPID":"b","auth":"c"}}`))
		req.Header.Set("Authorization", "Bearer tok")
		srv.NewHTTPHandler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("rejects_oversized_body", func(t *testing.T) {
		srv := New(mgr, nil, "test", WithSessionUploadToken("tok"), WithCookieSaver(&stubCookieSaver{}))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(bytes.Repeat([]byte("a"), maxSessionBodyBytes+1)))
		req.Header.Set("Authorization", "Bearer tok")
		srv.NewHTTPHandler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	t.Run("returns_422_when_walmart_refuses_session", func(t *testing.T) {
		saver := &stubCookieSaver{err: errors.Join(accounts.ErrSessionRejected, errors.New("HTTP 412"))}
		srv := New(mgr, nil, "test", WithSessionUploadToken("tok"), WithCookieSaver(saver))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(`{"account":"jason","cookies":{"CID":"a","SPID":"b","auth":"c"}}`))
		req.Header.Set("Authorization", "Bearer tok")
		srv.NewHTTPHandler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	})
}

func TestSessionUploadWithBcryptHash(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("shared-gateway-secret"), bcrypt.MinCost)
	require.NoError(t, err)

	mgr := accounts.NewManager(accounts.Config{SessionDir: t.TempDir()})
	srv := New(mgr, nil, "test", WithSessionUploadBcryptHash(string(hash)), WithCookieSaver(&stubCookieSaver{}))
	handler := srv.NewHTTPHandler()

	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	badReq.Header.Set("Authorization", "Bearer wrong")
	handler.ServeHTTP(badRec, badReq)
	assert.Equal(t, http.StatusUnauthorized, badRec.Code)

	okRec := httptest.NewRecorder()
	okReq := httptest.NewRequest(http.MethodGet, "/session/status", nil)
	okReq.Header.Set("Authorization", "Bearer shared-gateway-secret")
	handler.ServeHTTP(okRec, okReq)
	assert.Equal(t, http.StatusOK, okRec.Code)
}

type noopWalmartAPI struct{}

func (noopWalmartAPI) GetPurchaseHistory(context.Context, walmart.PurchaseHistoryRequest) (*walmart.PurchaseHistoryResponse, error) {
	return nil, nil
}
func (noopWalmartAPI) GetRecentOrders(context.Context, int) ([]walmart.OrderSummary, error) {
	return nil, nil
}
func (noopWalmartAPI) SearchOrders(context.Context, string, int) ([]walmart.OrderSummary, error) {
	return nil, nil
}
func (noopWalmartAPI) GetOrderAutoDetect(context.Context, string) (*walmart.Order, error) {
	return nil, nil
}
func (noopWalmartAPI) GetOrderWithGroup(context.Context, string, string, bool) (*walmart.Order, error) {
	return nil, nil
}
func (noopWalmartAPI) GetOrderLedger(context.Context, string) (*walmart.OrderLedger, error) {
	return nil, nil
}

type fixedMtimeCookieSaver struct {
	fixedTime time.Time
}

func (f *fixedMtimeCookieSaver) Save(req accounts.CookieSaveRequest) (accounts.SaveResult, error) {
	res, err := accounts.SaveFromCookies(req)
	if err != nil {
		return res, err
	}
	if chtimesErr := os.Chtimes(req.TargetPath, f.fixedTime, f.fixedTime); chtimesErr != nil {
		return accounts.SaveResult{}, chtimesErr
	}
	return res, nil
}

func (f *fixedMtimeCookieSaver) SaveAndVerify(_ context.Context, req accounts.CookieSaveRequest) (accounts.SaveResult, error) {
	res, err := f.Save(req)
	if err == nil {
		res.Verified = true
	}
	return res, err
}

func TestSessionUploadEvictsCachedClientEvenWithSameModTime(t *testing.T) {
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	factoryCalls := 0
	mgr := accounts.NewManager(accounts.Config{
		SessionDir: dir,
		Factory: func(cookieFile string) (accounts.WalmartAPI, error) {
			factoryCalls++
			return noopWalmartAPI{}, nil
		},
	})
	saver := &fixedMtimeCookieSaver{fixedTime: fixed}
	srv := New(mgr, nil, "test", WithSessionUploadToken("tok"), WithCookieSaver(saver))
	handler := srv.NewHTTPHandler()

	// Seed initial session and warm the cached client.
	path, err := mgr.PathFor("jason")
	require.NoError(t, err)
	_, err = saver.Save(accounts.CookieSaveRequest{
		Account:    "jason",
		TargetPath: path,
		Cookies:    map[string]string{"CID": "old", "SPID": "old", "auth": "old"},
	})
	require.NoError(t, err)
	require.NoError(t, mgr.WithClient("jason", func(_ string, _ accounts.WalmartAPI) error { return nil }))
	require.Equal(t, 1, factoryCalls)

	// Upload a fresh session whose mtime collides with the previous write.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(`{"account":"jason","cookies":{"CID":"new","SPID":"new","auth":"new"}}`))
	req.Header.Set("Authorization", "Bearer tok")
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// Next tool call MUST rebuild the client instead of reusing the stale cached one.
	require.NoError(t, mgr.WithClient("jason", func(_ string, _ accounts.WalmartAPI) error { return nil }))
	assert.Equal(t, 2, factoryCalls, "expected POST /session to evict cached Walmart client even on mtime collision")
}

func TestSessionUploadPreservesExistingFileOnVerificationFailure(t *testing.T) {
	dir := t.TempDir()
	mgr := accounts.NewManager(accounts.Config{SessionDir: dir})
	path, err := mgr.PathFor("jason")
	require.NoError(t, err)
	_, err = accounts.SaveFromCookies(accounts.CookieSaveRequest{
		Account:    "jason",
		TargetPath: path,
		Cookies:    map[string]string{"CID": "good-cid", "SPID": "good-spid", "auth": "good-auth"},
	})
	require.NoError(t, err)
	original, err := os.ReadFile(path)
	require.NoError(t, err)

	saver := &stubCookieSaver{err: errors.Join(accounts.ErrSessionRejected, errors.New("HTTP 412"))}
	srv := New(mgr, nil, "test", WithSessionUploadToken("tok"), WithCookieSaver(saver))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(`{"account":"jason","cookies":{"CID":"bad","SPID":"bad","auth":"bad"}}`))
	req.Header.Set("Authorization", "Bearer tok")
	srv.NewHTTPHandler().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(original), string(after))
}
