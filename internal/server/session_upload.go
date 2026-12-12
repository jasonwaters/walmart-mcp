package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/jasonwaters/walmart-mcp/internal/accounts"
	"golang.org/x/crypto/bcrypt"
)

const maxSessionBodyBytes = 1 << 20

// CookieSaver persists an uploaded browser cookie snapshot, optionally verifying it.
type CookieSaver interface {
	Save(req accounts.CookieSaveRequest) (accounts.SaveResult, error)
	SaveAndVerify(ctx context.Context, req accounts.CookieSaveRequest) (accounts.SaveResult, error)
}

type defaultCookieSaver struct{}

func (defaultCookieSaver) Save(req accounts.CookieSaveRequest) (accounts.SaveResult, error) {
	return accounts.SaveFromCookies(req)
}

func (defaultCookieSaver) SaveAndVerify(ctx context.Context, req accounts.CookieSaveRequest) (accounts.SaveResult, error) {
	return accounts.SaveAndVerifyFromCookies(ctx, req)
}

type sessionUploadPayload struct {
	Account      string            `json:"account"`
	Cookies      map[string]string `json:"cookies"`
	UserAgent    string            `json:"user_agent,omitempty"`
	GetOrderHash string            `json:"get_order_hash,omitempty"`
	Verify       *bool             `json:"verify,omitempty"`
}

func staticTokenVerifier(expected string) func(string) bool {
	expectedBytes := []byte(expected)
	return func(candidate string) bool {
		return subtle.ConstantTimeCompare([]byte(candidate), expectedBytes) == 1
	}
}

func bcryptTokenVerifier(hash string) func(string) bool {
	hashBytes := []byte(hash)
	return func(candidate string) bool {
		return bcrypt.CompareHashAndPassword(hashBytes, []byte(candidate)) == nil
	}
}

func (s *Server) registerSessionEndpoints(mux *http.ServeMux) {
	if s.verifyUploadToken == nil {
		return
	}
	mux.HandleFunc("POST /session", s.requireUploadAuth(s.handleSessionUpload))
	mux.HandleFunc("GET /session/status", s.requireUploadAuth(s.handleSessionStatusHTTP))
}

func (s *Server) requireUploadAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok || !s.verifyUploadToken(token) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func extractBearerToken(header string) (string, bool) {
	scheme, token, found := strings.Cut(strings.TrimSpace(header), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
		return "", false
	}
	return strings.TrimSpace(token), true
}

func (s *Server) handleSessionUpload(w http.ResponseWriter, r *http.Request) {
	saveReq, shouldVerify, statusCode, err := s.parseUploadRequest(r)
	if err != nil {
		writeJSONError(w, statusCode, err.Error())
		return
	}

	res, err := s.persistUploadedSession(r.Context(), saveReq, shouldVerify)
	if err != nil {
		writeJSONError(w, classifySaveError(err), err.Error())
		return
	}

	s.accounts.Invalidate(res.Account)

	s.logger.Info("session updated via upload endpoint",
		"account", res.Account,
		"cookie_count", res.CookieCount,
		"verified", res.Verified,
	)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) parseUploadRequest(r *http.Request) (accounts.CookieSaveRequest, bool, int, error) {
	payload, statusCode, err := decodeSessionPayload(r.Body)
	if err != nil {
		return accounts.CookieSaveRequest{}, false, statusCode, err
	}

	account := strings.TrimSpace(payload.Account)
	if account == "" {
		account = "default"
	}
	if err := accounts.ValidateAccountName(account); err != nil {
		return accounts.CookieSaveRequest{}, false, http.StatusBadRequest, err
	}

	targetPath, err := s.accounts.PathFor(account)
	if err != nil {
		return accounts.CookieSaveRequest{}, false, http.StatusInternalServerError, err
	}

	req := accounts.CookieSaveRequest{
		Cookies:      payload.Cookies,
		UserAgent:    payload.UserAgent,
		GetOrderHash: payload.GetOrderHash,
		Account:      account,
		TargetPath:   targetPath,
		Logger:       s.logger,
	}
	shouldVerify := payload.Verify == nil || *payload.Verify
	return req, shouldVerify, http.StatusOK, nil
}

func (s *Server) persistUploadedSession(ctx context.Context, req accounts.CookieSaveRequest, shouldVerify bool) (accounts.SaveResult, error) {
	if shouldVerify {
		return s.cookieSaver.SaveAndVerify(ctx, req)
	}
	return s.cookieSaver.Save(req)
}

func (s *Server) handleSessionStatusHTTP(w http.ResponseWriter, _ *http.Request) {
	statuses, _, err := s.collectStatuses("")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": statuses})
}

func decodeSessionPayload(body io.Reader) (sessionUploadPayload, int, error) {
	if body == nil {
		return sessionUploadPayload{}, http.StatusBadRequest, errors.New("request body is required")
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxSessionBodyBytes+1))
	if err != nil {
		return sessionUploadPayload{}, http.StatusBadRequest, fmt.Errorf("read request body: %w", err)
	}
	if len(raw) > maxSessionBodyBytes {
		return sessionUploadPayload{}, http.StatusRequestEntityTooLarge, fmt.Errorf("request body exceeds %d bytes", maxSessionBodyBytes)
	}

	var payload sessionUploadPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return sessionUploadPayload{}, http.StatusBadRequest, fmt.Errorf("invalid JSON payload: %w", err)
	}
	return payload, http.StatusOK, nil
}

func classifySaveError(err error) int {
	switch {
	case errors.Is(err, accounts.ErrSessionRejected):
		return http.StatusUnprocessableEntity
	case errors.Is(err, accounts.ErrInvalidSession):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"internal marshal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
