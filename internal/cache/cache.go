package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const (
	dirPermissions  = 0o700
	filePermissions = 0o600

	// RecentOrderTTL keeps recent/in-flight orders cached briefly to absorb retries
	// while still picking up tip or substitution adjustments later.
	RecentOrderTTL = 1 * time.Hour

	// SettledAgeThreshold is how old an order must be before we treat it as immutable.
	SettledAgeThreshold = 7 * 24 * time.Hour
)

var safeIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type envelope[T any] struct {
	CachedAt time.Time `json:"cached_at"`
	TTL      int64     `json:"ttl_seconds,omitempty"` // 0 means never expires
	Data     T         `json:"data"`
}

// Store persists fetched Walmart orders and payment ledgers under a private directory
// so repeated or resumed bulk audits avoid redundant requests to Walmart.
type Store struct {
	baseDir string
}

// New creates a Store rooted at baseDir. When baseDir is empty, caching is disabled.
func New(baseDir string) *Store {
	return &Store{baseDir: baseDir}
}

// Get loads a cached item if present and not expired.
func Get[T any](s *Store, account, kind, id string, now time.Time) (T, bool) {
	var zero T
	path, err := s.entryPath(account, kind, id)
	if err != nil {
		return zero, false
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return zero, false
	}

	var env envelope[T]
	if err := json.Unmarshal(raw, &env); err != nil {
		return zero, false
	}
	if env.TTL > 0 && now.Sub(env.CachedAt) > time.Duration(env.TTL)*time.Second {
		return zero, false
	}
	return env.Data, true
}

// Put atomically writes a cached item with 0600 permissions. A ttl of 0 means
// the entry is treated as settled/immutable.
func Put[T any](s *Store, account, kind, id string, value T, ttl time.Duration, now time.Time) error {
	path, err := s.entryPath(account, kind, id)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirPermissions); err != nil {
		return fmt.Errorf("create cache dir: %w", err)
	}

	env := envelope[T]{
		CachedAt: now.UTC(),
		TTL:      int64(ttl / time.Second),
		Data:     value,
	}
	data, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal cache entry: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".cache-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp cache file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := tmp.Chmod(filePermissions); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// TTLForOrderDate returns 0 (immutable) for orders older than SettledAgeThreshold,
// and RecentOrderTTL for recent or unparseable order dates.
func TTLForOrderDate(orderDate string, now time.Time) time.Duration {
	if orderDate == "" {
		return RecentOrderTTL
	}
	parsed, err := time.Parse(time.RFC3339, orderDate)
	if err != nil {
		return RecentOrderTTL
	}
	if now.Sub(parsed) >= SettledAgeThreshold {
		return 0
	}
	return RecentOrderTTL
}

func (s *Store) entryPath(account, kind, id string) (string, error) {
	if s == nil || s.baseDir == "" {
		return "", errors.New("cache disabled")
	}
	if !safeIDPattern.MatchString(account) || !safeIDPattern.MatchString(kind) || !safeIDPattern.MatchString(id) {
		return "", errors.New("invalid cache key")
	}
	return filepath.Join(s.baseDir, account, fmt.Sprintf("%s-%s.json", kind, id)), nil
}
