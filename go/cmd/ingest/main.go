//go:build libavcodec && cgo

// 这是一个“验收工具”，不是业务程序：只读流、只打一行统计，不推理、不写库。
//
// 它的作用是回答一个问题：拉下来的画面，时间到底对不对得上？
// 跑一段（比如 40 秒）之后会打印：解了多少帧、多少帧的时间来自 RTCP、
// 多少帧是 SR 缺失时本机凑的，以及“本机收到帧的时间 - SR 换算的帧时间”的最小/最大值。
// 那个差值（rtcp_receive_delta_ms）在异机测量时会混进两端时钟差和网络传输时间，
// 所以只能当参考，不能直接当成采集延迟。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Squid2333/invisiscan-ai/go/internal/ingest"
)

func main() {
	// 四个参数：地址（也读环境变量，免得到处贴内网 URL）、测多久、
	// SR 等多久算超时（调试回退行为时可以调到 3s，不用真等 30 秒）、是否打印 SR 间隔。
	url := flag.String("url", os.Getenv("INVISISCAN_RTSP_URL"), "RTSP 地址，默认读 INVISISCAN_RTSP_URL")
	duration := flag.Duration("duration", 0, "测量时长，0 表示持续读取")
	srTimeout := flag.Duration("sr-timeout", 30*time.Second, "启用本机时间前允许缺失 SR 的时间")
	verbose := flag.Bool("verbose", false, "记录 SR 到达间隔")
	flag.Parse()

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	if err := run(*url, *duration, *srTimeout, logger); err != nil {
		logger.Error("拉流测量失败", "error", err)
		os.Exit(1)
	}
}

// run 负责真正跑一次测量：拉起拉流循环，在每一帧上做简单的统计。
//
// 统计口径很直白：
//   - frames：一共交出来多少帧；
//   - fallback：其中多少帧的时间是本机凑的（SR 断了）；
//   - rtcp_receive_delta：对 RTCP 帧，算“本机收到时间 - SR 换算时间”，取最小/最大。
//
// 第一帧的 delta 直接赋初值，后面再逐个取 min/max，避免用 0 当初始值把最小值压没。
func run(url string, duration, srTimeout time.Duration, logger *slog.Logger) error {
	if url == "" || duration < 0 {
		return fmt.Errorf("请提供 RTSP 地址，测量时长不能为负数")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, duration)
		defer cancel()
	}

	var frames, fallback int
	var firstTime, lastTime time.Time
	var minDelta, maxDelta time.Duration
	err := ingest.Run(ctx, url, ingest.Options{SenderReportTimeout: srTimeout, ReconnectDelay: time.Second}, logger,
		func(frame ingest.Frame) {
			if frames == 0 {
				firstTime = frame.Time
				logger.Info("首帧已解码", "width", frame.Width, "height", frame.Height, "frame_time", frame.Time,
					"clock_source", frame.ClockSource, "rtp_seq", frame.RTPSequence, "rtp_timestamp", frame.RTPTimestamp)
			}
			lastTime = frame.Time
			if frame.ClockSource == ingest.ClockFallbackLocal {
				fallback++
			} else {
				delta := frame.ReceivedAt.Sub(frame.Time)
				if frames == fallback {
					minDelta, maxDelta = delta, delta
				} else {
					minDelta, maxDelta = min(minDelta, delta), max(maxDelta, delta)
				}
			}
			frames++
		})
	if err != nil {
		return err
	}
	if frames == 0 {
		return fmt.Errorf("测量期间没有可用的解码帧")
	}
	fields := []any{"frames", frames, "rtcp_frames", frames - fallback, "fallback_frames", fallback,
		"first_frame_time", firstTime, "last_frame_time", lastTime, "frame_span", lastTime.Sub(firstTime).Seconds()}
	if frames > fallback {
		fields = append(fields, "rtcp_receive_delta_min_ms", minDelta.Milliseconds(), "rtcp_receive_delta_max_ms", maxDelta.Milliseconds())
	}
	logger.Info("拉流测量结束", fields...)
	return nil
}
