package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sampleOrder struct {
	ID    string  `json:"id"`
	Total float64 `json:"total"`
}

func TestPutAndGetImmutableEntry(t *testing.T) {
	dir := t.TempDir()
	store := New(dir)
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)

	require.NoError(t, Put(store, "alice", "order", "2000123", sampleOrder{ID: "2000123", Total: 42.50}, 0, now))

	got, ok := Get[sampleOrder](store, "alice", "order", "2000123", now.Add(30*24*time.Hour))
	require.True(t, ok)
	assert.Equal(t, 42.50, got.Total)

	info, err := os.Stat(filepath.Join(dir, "alice", "order-2000123.json"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestEntryExpiresAfterTTL(t *testing.T) {
	store := New(t.TempDir())
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)

	require.NoError(t, Put(store, "alice", "order", "2000999", sampleOrder{ID: "2000999"}, RecentOrderTTL, now))

	_, ok := Get[sampleOrder](store, "alice", "order", "2000999", now.Add(30*time.Minute))
	assert.True(t, ok)

	_, ok = Get[sampleOrder](store, "alice", "order", "2000999", now.Add(2*time.Hour))
	assert.False(t, ok)
}

func TestTTLForOrderDate(t *testing.T) {
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	assert.Equal(t, time.Duration(0), TTLForOrderDate("2026-11-01T10:00:00Z", now))
	assert.Equal(t, RecentOrderTTL, TTLForOrderDate("2026-12-10T10:00:00Z", now))
	assert.Equal(t, RecentOrderTTL, TTLForOrderDate("not-a-date", now))
}

func TestRejectsUnsafeCacheKeys(t *testing.T) {
	store := New(t.TempDir())
	err := Put(store, "../bad", "order", "123", sampleOrder{}, 0, time.Now())
	assert.Error(t, err)
}
