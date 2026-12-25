package models

import (
	"math"
	"testing"
)

func TestDashboardMultiplierRange(t *testing.T) {
	for _, tc := range []struct {
		value float64
		ok    bool
	}{
		{1, true},
		{0.5, true},
		{MaxDashboardMultiplier, true},
		{0, false},
		{-1, false},
		{MaxDashboardMultiplier + 0.1, false},
		// NaN 能混过「越界就拒绝」的检查，同样必须拒绝。
		{math.NaN(), false},
	} {
		settings := DefaultRuntimeSettings()
		settings.DashboardMultiplier = tc.value
		if err := settings.Validate(); (err == nil) != tc.ok {
			t.Errorf("multiplier %v: err = %v, want ok = %v", tc.value, err, tc.ok)
		}
	}
}

// 正文按块存储后，保留条数和单条上限可以远超存整份快照时的 10,000 行和 1 MiB。
func TestLogBodyLimitsRange(t *testing.T) {
	for _, tc := range []struct {
		keep, maxBytes int64
		ok             bool
	}{
		{1, 0, true},
		{MaxLogBodyKeepCount, MaxLogBodyMaxBytes, true},
		{0, 0, false},
		{MaxLogBodyKeepCount + 1, 0, false},
		{1, MaxLogBodyMaxBytes + 1, false},
		{1, -1, false},
	} {
		settings := DefaultRuntimeSettings()
		settings.LogBodyKeepCount, settings.LogBodyMaxBytes = tc.keep, tc.maxBytes
		if err := settings.Validate(); (err == nil) != tc.ok {
			t.Errorf("keep %d, max %d: err = %v, want ok = %v", tc.keep, tc.maxBytes, err, tc.ok)
		}
	}
}
