package ingest

import (
	"testing"
	"time"
)

func TestFrameClock(t *testing.T) {
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	const rate, timeout = 90_000, 30 * time.Second
	t.Run("先等待首个报告再使用 RTCP", func(t *testing.T) {
		var clock frameClock
		if got, source := clock.frameTime(start, time.Time{}, time.Time{}, 0, rate, timeout); !got.IsZero() || source != "" {
			t.Fatalf("首个 SR 前应丢帧: got %v %s", got, source)
		}
		report := start.Add(10 * time.Second)
		want := report.Add(-40 * time.Millisecond)
		if got, source := clock.frameTime(report, report, want, 900_000, rate, timeout); !got.Equal(want) || source != ClockRTCP {
			t.Fatalf("应保留 SR 换算时间: got %v %s, want %v", got, source, want)
		}
	})
	t.Run("首个报告从未到达", func(t *testing.T) {
		var clock frameClock
		clock.frameTime(start, time.Time{}, time.Time{}, 0, rate, timeout)
		at := start.Add(timeout)
		got, source := clock.frameTime(at, time.Time{}, time.Time{}, 2_700_000, rate, timeout)
		if !got.Equal(at) || source != ClockFallbackLocal {
			t.Fatalf("超时后应回退本机时间: got %v %s", got, source)
		}
	})
	t.Run("报告过期后沿 RTP 时间轴回退并恢复", func(t *testing.T) {
		var clock frameClock
		clock.frameTime(start, start, start, 0, rate, timeout)
		at := start.Add(timeout)
		first, source := clock.frameTime(at, start, at.Add(-time.Second), 2_700_000, rate, timeout)
		if !first.Equal(at) || source != ClockFallbackLocal {
			t.Fatalf("不能持续使用旧报告: got %v %s", first, source)
		}
		next, source := clock.frameTime(at.Add(200*time.Millisecond), start, time.Time{}, 2_703_600, rate, timeout)
		if !next.Equal(first.Add(40*time.Millisecond)) || source != ClockFallbackLocal {
			t.Fatalf("应沿用 RTP 的 40ms 帧间隔: got %v %s", next, source)
		}
		report := at.Add(time.Second)
		want := report.Add(-3 * time.Millisecond)
		got, source := clock.frameTime(report, report, want, 2_790_000, rate, timeout)
		if !got.Equal(want) || source != ClockRTCP {
			t.Fatalf("新 SR 到达后应恢复 RTCP: got %v %s", got, source)
		}
	})
}

func TestFrameTimeAcrossSessions(t *testing.T) {
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	last := start
	for _, delta := range []time.Duration{-time.Second, 0, time.Millisecond} {
		next := start.Add(delta)
		if got := advancesFrameTime(last, next); got != (delta > 0) {
			t.Fatalf("重连或恢复 SR 后，仅递增的帧时间可输出: delta=%s", delta)
		}
	}
}
