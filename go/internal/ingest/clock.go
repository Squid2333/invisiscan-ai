package ingest

import "time"

// ClockSource 记录这一帧的时间是从哪来的，方便事后判断可信度、也方便告警。
//
//   - rtcp：从 RTCP Sender Report 换算出的绝对时间，正常情况都走这个。
//   - fallback_local：SR 连续 30 秒没到，只能拿本机收到这帧的时间当锚点凑合，会告警。
type ClockSource string

const (
	ClockRTCP          ClockSource = "rtcp"
	ClockFallbackLocal ClockSource = "fallback_local"
)

type senderReportAnchor struct {
	receivedAt   time.Time
	ntpTime      time.Time
	rtpTimestamp uint32
}

func (a senderReportAnchor) frameTime(timestamp uint32, rate int) time.Time {
	if a.ntpTime.IsZero() {
		return time.Time{}
	}
	// RTP 时间戳是 32 位计数。先相减再转为有符号值，能处理回绕和早于锚点的帧。
	delta := int32(timestamp - a.rtpTimestamp)
	return a.ntpTime.Add(time.Duration(delta) * time.Second / time.Duration(rate))
}

func decodeNTP(raw uint64, receivedAt time.Time) time.Time {
	const epochOffset int64 = 2_208_988_800
	const era int64 = 1 << 32
	reference := receivedAt.Unix() + epochOffset
	seconds := (reference &^ (era - 1)) | int64(raw>>32)
	if seconds-reference > era/2 {
		seconds -= era
	} else if reference-seconds > era/2 {
		seconds += era
	}
	// 低 32 位表示 2^-32 秒的分数。gortsplib v4 将它直接当成纳秒，换算会偏大。
	nanos := int64((raw & 0xffffffff) * 1_000_000_000 >> 32)
	return time.Unix(seconds-epochOffset, nanos).UTC()
}

// frameClock 负责回答“这一帧到底是几点”。它记住两个锚点：
// 第一帧的到达时间（判断 SR 到底迟到多久），以及回退时用的“本机时间 + 当时 RTP 时间戳”。
type frameClock struct {
	firstFrame time.Time
	anchorTime time.Time
	anchorPTS  int64
}

// frameTime 算这一帧的时间，判断顺序就三步：
//
//  1. 有 SR 且没超时 → 走 RTCP。公式是：
//     SR 里的 NTP 时间 + (当前 RTP 时间戳 - SR 里的 RTP 时间戳) / 90000
//     90000 是 H.264 的时钟频率，所以时间戳差 90000 就是差 1 秒。
//     ntp 是由 senderReportAnchor 换算出的帧时间；这里只判断报告是否还有效。
//
//  2. 一次 SR 都没收到 → 返回零值，调用方把帧丢掉。只预热解码器、不出画面。
//     启动那几秒画面里一般没人，丢掉比“缓存几秒再回填”省事得多。
//
//  3. SR 缺失超过 timeout（默认 30 秒）→ 回退成本机时间：以“第一次回退时的到达时间、
//     当时的 RTP 时间戳”为锚点，之后按 RTP 时间戳差往前推。
//     用 RTP 间隔而不是每次的到达时间，是为了不把网络抖动当成帧间隔，否则时间会一顿一顿的。
func (c *frameClock) frameTime(
	arrival, lastReport, ntp time.Time, pts int64, rate int, timeout time.Duration,
) (time.Time, ClockSource) {
	if c.firstFrame.IsZero() {
		c.firstFrame = arrival
	}
	if !lastReport.IsZero() && !ntp.IsZero() && arrival.Sub(lastReport) < timeout {
		c.anchorTime = time.Time{}
		return ntp.UTC(), ClockRTCP
	}
	if lastReport.IsZero() {
		lastReport = c.firstFrame
	}
	if arrival.Sub(lastReport) < timeout {
		return time.Time{}, ""
	}
	if c.anchorTime.IsZero() {
		c.anchorTime, c.anchorPTS = arrival.UTC(), pts
	}
	delta := pts - c.anchorPTS
	offset := time.Duration(delta/int64(rate))*time.Second +
		time.Duration(delta%int64(rate))*time.Second/time.Duration(rate)
	return c.anchorTime.Add(offset), ClockFallbackLocal
}

// 重连和时间源切换可能让新时间落在已发出的帧之前。只丢弃这些帧，保留之后可用帧的原始时间。
func advancesFrameTime(last, next time.Time) bool {
	return next.After(last)
}
