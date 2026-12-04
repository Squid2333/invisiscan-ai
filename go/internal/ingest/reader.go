//go:build libavcodec && cgo

package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/bluenviron/gortsplib/v4"
	"github.com/bluenviron/gortsplib/v4/pkg/base"
	"github.com/bluenviron/gortsplib/v4/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// pendingFrameLimit 同时“已提交但还没解码出来”的帧最多这么多。
// 正常解码延迟就几帧，堆到 128 还没输出，说明解码器卡死了，直接报错重连，
// 免得内存一直涨。
const pendingFrameLimit = 128

// Options 两个超时/间隔参数，命令行能改，测试里也会调小。
type Options struct {
	SenderReportTimeout time.Duration // 多久没收到 SR 就回退成本机时间
	ReconnectDelay      time.Duration // 断了之后等多久再重连
}

// Run 是拉流的总入口：连上 → 收包 → 拼帧 → 解码 → 一帧一帧交出去，断了自动重连。
//
// 一次完整的过程是这样：
//  1. 用 RTSP 协商（Describe 拿流描述、Setup 建通道、Play 开始播），确认里面有 H.264；
//  2. 收 RTP 包，序号连续才要，断档整帧扔（见 rtp_h264.go）；
//  3. 交给 libavcodec 解码成 BGR 图（见 h264_libavcodec.go）；
//  4. 每帧用 clock.go 算时间，并记下时间是从 RTCP 来的还是本机凑的；
//  5. 交给 consume 之前先检查时间是否递增，倒退的直接丢。
//
// 为什么要自己写这些而不是 OpenCV 一行 VideoCapture：OpenCV 只给画面，
// 把每帧的时间戳全丢了，而事件起止时间、轨迹补齐、双库复制都靠这个时间。
//
// 重连策略很朴素：出错就等一会儿，重来一遍。lastTime 跨会话保留，
// 保证重连后不会输出比断线前更早的帧（时间倒流会让下游事务乱掉）。
func Run(ctx context.Context, url string, options Options, logger *slog.Logger, consume func(Frame)) error {
	u, err := base.ParseURL(url)
	if err != nil {
		return fmt.Errorf("解析 RTSP 地址: %w", err)
	}
	if options.SenderReportTimeout <= 0 || options.ReconnectDelay <= 0 {
		return fmt.Errorf("SR 超时和重连间隔必须大于零")
	}

	var lastTime time.Time
	var lastSource ClockSource
	var sessionID uint64
	for ctx.Err() == nil {
		sessionID++
		err := readSession(ctx, u, options.SenderReportTimeout, logger, func(frame Frame) {
			if frame.ClockSource != lastSource {
				switch {
				case frame.ClockSource == ClockFallbackLocal:
					logger.Warn("RTCP SR 长时间缺失，使用本机帧时间")
				case lastSource == ClockFallbackLocal:
					logger.Info("已恢复 RTCP 帧时间")
				}
				lastSource = frame.ClockSource
			}
			frame.SessionID = sessionID
			consume(frame)
		}, &lastTime)
		if ctx.Err() != nil {
			break
		}
		logger.Warn("RTSP 读取中断，等待重连", "error", err, "delay", options.ReconnectDelay)
		timer := time.NewTimer(options.ReconnectDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return nil
}

// readSession 处理“一次连接”：从握手一直干到断开，断了交给外面的 Run 重连。
//
// 解码器每次连接都新建一个，不复用：重连的可能是另一路流，分辨率、SPS/PPS
// 参数都可能变，留着旧解码器的状态只会把画面搞花。
//
// lastTime 由调用方传进来、跨会话共享，专门用来挡住“重连后时间倒退”的帧。
func readSession(
	ctx context.Context, u *base.URL, srTimeout time.Duration, logger *slog.Logger,
	consume func(Frame), lastTime *time.Time,
) error {
	decoder, err := newH264Decoder()
	if err != nil {
		return err
	}
	defer decoder.close()

	// 走 TCP 而不是 UDP：局域网带宽不紧张，但 UDP 丢一个包就整帧报废，
	// 而我们要的是时间连续，宁愿多几十毫秒延迟换稳定。
	transport := gortsplib.TransportTCP
	client := gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Transport: &transport}
	if err := client.Start2(); err != nil {
		return fmt.Errorf("启动 RTSP 客户端: %w", err)
	}
	// 三个计数器只在会话结束时打一行日志，用来判断流本身健不健康。
	var streamSeen bool
	var noTime, backwards, damaged int
	stop := context.AfterFunc(ctx, client.Close)
	defer func() {
		stop()
		client.Close()
		if streamSeen {
			logger.Info("RTSP 会话结束", "等待帧时间丢弃", noTime, "时间未递增丢弃", backwards, "解包错误", damaged)
		}
	}()

	// RTSP 的握手三步：Describe 问“你有哪些流”，Setup 建通道，Play 才开始推数据。
	desc, _, err := client.Describe(u)
	if err != nil {
		return fmt.Errorf("读取 RTSP 流描述: %w", err)
	}
	var video *format.H264
	media := desc.FindFormat(&video)
	if media == nil {
		return fmt.Errorf("RTSP 流不含 H.264 视频")
	}
	rtpDecoder, err := video.CreateDecoder()
	if err != nil {
		return fmt.Errorf("创建 H.264 RTP 解包器: %w", err)
	}
	if _, err := client.Setup(desc.BaseURL, media, 0, 0); err != nil {
		return fmt.Errorf("建立 H.264 RTSP 通道: %w", err)
	}

	// 库里给的是“单个 RTP 载荷/分片”的解包器，把它塞进我们自己的拼帧器：
	// 一帧常常有几十上百个包，光靠库的整帧接口收不齐（它默认一帧最多 25 个 NAL）。
	assembler := h264AccessUnits{nalus: rtpDecoder}
	rate := video.ClockRate()
	sps, pps := video.SafeParams()
	var started bool
	var ssrc uint32
	var anchor senderReportAnchor
	startReading := time.Now()
	var clock frameClock
	// pending 存“已经交给解码器、但画面还没吐出来”的帧，key 是 PTS。
	// 解码输出时按 PTS 取回对应的 RTP 元信息（序号、时间戳、时间），
	// 这样即使有 B 帧重排或解码缓冲，时间也不会贴到别的画面上。
	pending := make(map[int64]Frame)
	failed := make(chan error, 1)
	var stopped bool

	// RTCP 里只关心 SenderReport（对讲机报时），其他包没用。
	// 记下最近一次收到的时间，clock.go 靠它判断“这表到底还准不准”。
	client.OnPacketRTCP(media, func(packet rtcp.Packet) {
		report, ok := packet.(*rtcp.SenderReport)
		if !ok || report.NTPTime == 0 || !streamSeen || report.SSRC != ssrc {
			return
		}
		now := time.Now()
		if anchor.receivedAt.IsZero() {
			logger.Info("收到首个 RTCP SR", "ssrc", report.SSRC, "seconds_since_setup", now.Sub(startReading).Seconds())
		} else {
			logger.Debug("收到 RTCP SR", "interval_seconds", now.Sub(anchor.receivedAt).Seconds())
		}
		anchor = senderReportAnchor{
			receivedAt: now, ntpTime: decodeNTP(report.NTPTime, now), rtpTimestamp: report.RTPTime,
		}
	})
	// TCP 的数据回调按接收顺序执行。解码器输出时用 PTS 取回对应 AU 的时间，
	// 即使 H.264 解码有延迟或 B 帧重排，也不会把时间贴给别的画面。
	client.OnPacketRTP(media, video, func(packet *rtp.Packet) {
		if stopped {
			return
		}
		err := func() error {
			arrival := time.Now()
			if !streamSeen {
				ssrc, streamSeen = packet.SSRC, true
			} else if ssrc != packet.SSRC {
				return fmt.Errorf("RTP SSRC 已变化")
			}
			pts, ok := client.PacketPTS2(media, packet)
			au, err := assembler.decode(packet)
			if err != nil {
				damaged++
				if damaged == 1 {
					logger.Warn("跳过损坏的 H.264 RTP 帧", "error", err)
				}
				return nil
			}
			if !ok || len(au) == 0 {
				return nil
			}
			// 必须等到一个关键帧（随机访问帧）才开始出画面：半路接进来的 P 帧
			// 没有参考帧，解出来就是花的。等到的这一帧顺手把 SPS/PPS 补在最前面。
			if !started {
				if !h264.IsRandomAccess(au) {
					return nil
				}
				started = true
				params := make([][]byte, 0, 2+len(au))
				if len(sps) != 0 {
					params = append(params, sps)
				}
				if len(pps) != 0 {
					params = append(params, pps)
				}
				au = append(params, au...)
			}
			if len(pending) >= pendingFrameLimit {
				return fmt.Errorf("H.264 解码长期未输出已提交帧")
			}
			// SPS/PPS 等参数包没有对应的输出画面，不占用待解码帧的记录。
			var frameSubmitted bool
			for _, nalu := range au {
				typ := nalu[0] & 0x1f
				if typ >= 1 && typ <= 5 {
					ntp := anchor.frameTime(packet.Timestamp, rate)
					frameTime, source := clock.frameTime(arrival, anchor.receivedAt, ntp, pts, rate, srTimeout)
					pending[pts] = Frame{Time: frameTime, ReceivedAt: arrival.UTC(), ClockSource: source,
						RTPSequence: packet.SequenceNumber, RTPTimestamp: packet.Timestamp}
					frameSubmitted = true
					break
				}
			}
			started := time.Now()
			if err := decoder.send(au, pts); err != nil {
				return err
			}
			if frameSubmitted {
				// 解码器可能晚几次调用才输出这张画面，按 PTS 保留提交耗时。
				frame := pending[pts]
				frame.DecodeTime = time.Since(started)
				pending[pts] = frame
			}
			for {
				started = time.Now()
				decodedPTS, width, height, ready, err := decoder.receive()
				receiveTime := time.Since(started)
				if err != nil || !ready {
					return err
				}
				frame, ok := pending[decodedPTS]
				delete(pending, decodedPTS)
				if !ok {
					return fmt.Errorf("解码帧的 PTS 没有对应的 RTP 数据")
				}
				if frame.Time.IsZero() {
					noTime++
					continue
				}
				if !advancesFrameTime(*lastTime, frame.Time) {
					backwards++
					continue
				}
				frame.Width, frame.Height = width, height
				started = time.Now()
				frame.BGR, err = decoder.pixels()
				frame.DecodeTime += receiveTime + time.Since(started)
				if err != nil {
					return err
				}
				*lastTime = frame.Time
				consume(frame)
			}
		}()
		if err != nil {
			stopped = true
			failed <- err
		}
	})

	// Play 之后服务端才开始真正发数据，回调里的包也是这之后才有。
	if _, err := client.Play(nil); err != nil {
		return fmt.Errorf("启动 RTSP 播放: %w", err)
	}
	logger.Info("已连接 H.264 RTSP 流", "rtp_clock_hz", rate)
	// 三个出口：主动取消、回调里报的错（比如解包失败）、连接正常结束。谁先来听谁的。
	done := make(chan error, 1)
	go func() { done <- client.Wait() }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-failed:
		return err
	case err := <-done:
		return err
	}
}
