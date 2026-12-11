package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPacerSkipsFirstCallAndAddsJitterAndPeriodicPause(t *testing.T) {
	var recorded []time.Duration
	pacer := &Pacer{
		minDelay:   2 * time.Second,
		maxDelay:   5 * time.Second,
		pauseEvery: 4,
		pauseMin:   10 * time.Second,
		pauseMax:   15 * time.Second,
		sleepFn: func(_ context.Context, d time.Duration) error {
			recorded = append(recorded, d)
			return nil
		},
	}

	ctx := context.Background()
	for range 5 {
		require.NoError(t, pacer.Wait(ctx))
	}

	require.Len(t, recorded, 4, "first call should not sleep")
	assert.GreaterOrEqual(t, recorded[0], 2*time.Second)
	assert.LessOrEqual(t, recorded[0], 5*time.Second)
	assert.GreaterOrEqual(t, recorded[1], 2*time.Second)
	assert.LessOrEqual(t, recorded[1], 5*time.Second)
	// 4th call (index 2 in recorded) triggers the periodic pause.
	assert.GreaterOrEqual(t, recorded[2], 10*time.Second)
	assert.LessOrEqual(t, recorded[2], 15*time.Second)
	assert.GreaterOrEqual(t, recorded[3], 2*time.Second)
	assert.LessOrEqual(t, recorded[3], 5*time.Second)
}

func TestNilPacerIsNoOp(t *testing.T) {
	var pacer *Pacer
	assert.NoError(t, pacer.Wait(context.Background()))
}
