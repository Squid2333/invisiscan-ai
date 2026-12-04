package ingest

import "time"

// Frame 是交给调用方的一帧：一张图，加上“这帧是几点”、这帧的包序号等元信息。
type Frame struct {
	SessionID    uint64        // 这是第几次 RTSP 连接，每重连一次加一；下游看到它变了就得重建感知会话
	Time         time.Time     // 媒体时间，后面写库、算事件起止都用这个
	ReceivedAt   time.Time     // 本机真正收到这一帧最后一个包的时间，只用来算偏差
	ClockSource  ClockSource   // 这个 Time 是 RTCP 对出来的，还是本机凑的
	RTPSequence  uint16        // 本帧最后一个 RTP 包的序号，排查丢包用
	RTPTimestamp uint32        // 本帧的 RTP 时间戳，和 Time 是一一对应的
	DecodeTime   time.Duration // 解码和 BGR 转换耗时，不含网络接收和等待输出。
	Width        int
	Height       int
	BGR          []byte // 按行紧密排列的 BGR24 像素，每次都是新分配的，调用方可以放心持有
}
