package ingest

import (
	"testing"
	"time"
)

func TestDecodeNTP(t *testing.T) {
	for _, reference := range []time.Time{
		time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
		time.Date(2036, 2, 7, 6, 28, 15, 0, time.UTC),
		time.Date(2036, 2, 7, 6, 28, 17, 0, time.UTC),
	} {
		for _, delta := range []time.Duration{-500 * time.Millisecond, 500 * time.Millisecond, 1500 * time.Millisecond} {
			want := reference.Add(delta)
			seconds := uint64(uint32(want.Unix() + 2_208_988_800))
			// 这些用例均为整秒加半秒，线上 NTP 小数为二进制 0.5。
			raw := seconds<<32 | 0x80000000
			if got := decodeNTP(raw, reference); !got.Equal(want) {
				t.Fatalf("NTP 0x%016x: got %v, want %v", raw, got, want)
			}
		}
	}
}

func TestSenderReportAnchorFrameTime(t *testing.T) {
	ntp := time.Date(2026, 11, 30, 0, 0, 0, 500_000_000, time.UTC)
	anchor := senderReportAnchor{ntpTime: ntp, rtpTimestamp: 0xfffffff0}
	for _, ticks := range []int32{-3600, 0, 3600} {
		want := ntp.Add(time.Duration(ticks) * time.Second / 90_000)
		if got := anchor.frameTime(anchor.rtpTimestamp+uint32(ticks), 90_000); !got.Equal(want) {
			t.Fatalf("RTP 偏移 %d: got %v, want %v", ticks, got, want)
		}
	}
}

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
