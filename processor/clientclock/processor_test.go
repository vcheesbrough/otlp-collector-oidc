package clientclock

import (
	"context"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/client"
	"go.opentelemetry.io/collector/pdata/pcommon"
)

// TestShiftEdges is a unit test because the ends of the timestamp range
// cannot be observed from outside: a time shifted to either end is dropped
// or clamped by the payload bounds before it reaches a sink. Everything a
// sink can see is the integration suite's (TestClientClock).
func TestShiftEdges(t *testing.T) {
	const latest = pcommon.Timestamp(math.MaxInt64)
	cases := []struct {
		name   string
		ts     pcommon.Timestamp
		offset time.Duration
		want   pcommon.Timestamp
	}{
		{name: "an unset time stays unset, forwards", ts: 0, offset: time.Hour, want: 0},
		{name: "an unset time stays unset, backwards", ts: 0, offset: -time.Hour, want: 0},
		{name: "forwards", ts: 1000, offset: 500, want: 1500},
		{name: "backwards", ts: 1000, offset: -400, want: 600},
		{name: "no offset", ts: 1000, offset: 0, want: 1000},
		{name: "back to the epoch stops short of unset", ts: 1000, offset: -1000, want: 1},
		{name: "back past the epoch stops short of unset", ts: 1000, offset: -time.Hour, want: 1},
		{name: "the longest way back", ts: 1000, offset: math.MinInt64 + 1, want: 1},
		{name: "forwards to the last time", ts: latest - 500, offset: 500, want: latest},
		{name: "forwards past the last time stops at it", ts: latest - 500, offset: time.Hour, want: latest},
		{name: "a time beyond the last is brought to it", ts: latest + 10, offset: 1, want: latest},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, shift(tc.ts, tc.offset), "%s: shift(%d, %d)", tc.name, tc.ts, tc.offset)
	}
}

// TestConfigValidate is a unit test because the shipped pipeline never
// renders a negative max_offset: MAX_CLIENT_CLOCK_OFFSET is refused first,
// by name, which the integration suite asserts. This is the component's own
// guard, for a mounted pipeline.
func TestConfigValidate(t *testing.T) {
	cases := []struct {
		name      string
		maxOffset time.Duration
		wantErr   error
	}{
		{name: "the default", maxOffset: defaultMaxOffset},
		{name: "zero corrects nothing", maxOffset: 0},
		{name: "negative", maxOffset: -time.Second, wantErr: ErrNegativeMaxOffset},
	}
	for _, tc := range cases {
		cfg := &Config{MaxOffset: tc.maxOffset}
		require.ErrorIs(t, cfg.Validate(), tc.wantErr, "%s: max_offset %v", tc.name, tc.maxOffset)
	}
	require.NoError(t, createDefaultConfig().(*Config).Validate())
}

// TestZeroBoundCorrectsNothing is a unit test because a stated time equal to
// the collector's clock to the nanosecond cannot be sent from outside: a
// request always spends time in transit. With a fake clock it can, and a
// zero bound must refuse even that; any other bound corrects it by nothing.
func TestZeroBoundCorrectsNothing(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	ctx := client.NewContext(context.Background(), client.Info{
		Metadata: client.NewMetadata(map[string][]string{Header: {strconv.FormatInt(now.UnixNano(), 10)}}),
	})
	cases := []struct {
		name      string
		maxOffset time.Duration
		want      outcome
	}{
		{name: "a zero bound", maxOffset: 0, want: outcomeOutOfBounds},
		{name: "the smallest bound", maxOffset: 1, want: outcomeCorrected},
	}
	for _, tc := range cases {
		c := &corrector{maxOffset: tc.maxOffset, now: func() time.Time { return now }}
		offset, got := c.offset(ctx)
		assert.Equal(t, tc.want, got, "%s: outcome %s, want %s", tc.name, got, tc.want)
		assert.Zero(t, offset, "%s: offset", tc.name)
	}
}
