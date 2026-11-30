// Package ingest 负责把一路真实 RTSP 视频拉下来，并给每一帧配上“这帧是几点”的时间。
//
// 三个协议各管一件事，别混：
//   - RTSP：打电话谈生意。只负责协商（我要看 live 这路流），不搬画面。
//   - RTP：真正拉货的车队。画面被切成一个个小包，每包带序号和时间戳。
//   - RTCP：对讲机。每 10 秒喊一次“我这边现在是几点”，用来对表（见 clock.go）。
//
// 为什么不用 OpenCV 的 VideoCapture 一行读流：它只给画面，把时间戳全丢了。
// 本项目的事件起止时间、轨迹补齐、双库复制都依赖精确帧时间，所以必须自己接 RTP 这一层。
// 协议细节都在 gortsplib / mediacommon / pion 这些库里，这里写的是“怎么用”，不是“怎么实现协议”。
package ingest

import (
	"errors"
	"fmt"

	"github.com/bluenviron/gortsplib/v4/pkg/format/rtph264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtp"
)

// maxNALUsPerFrame 一帧最多允许多少个 NAL（切片单元）。
// 正常 x264 一帧几十个 NAL，给到 256 只是防止异常流把内存撑爆，不是性能参数。
const maxNALUsPerFrame = 256

// h264AccessUnits 负责“拼货”：把散在多个 RTP 包里的碎片拼成一整帧。
//
// 一帧通常不是一两个包，而是几十到几百个：网络一个包最多装 1200–1400 字节，
// 1440×2560 的关键帧压缩后还有 100–300 KB，一切就是 70–200 个包。
// 判断“这些包属于同一帧”靠两件事：
//  1. RTP 时间戳完全相同，下一帧时间戳才会变；
//  2. 一帧最后一个包的 Marker 位置 1。
type h264AccessUnits struct {
	nalus      *rtph264.Decoder // 库里的单包/分片解包器，FU-A 这种“一个 NAL 被切开”靠它拼回
	au         [][]byte         // 当前这一帧已经收到的所有 NAL，收齐后整体交出去
	size       int              // 累计字节数，防止一帧无限膨胀
	timestamp  uint32           // 当前这一帧的 RTP 时间戳，用来判断后续包是不是同一帧
	lastSeq    uint16           // 上一包的序号，用来发现丢包
	unfinished bool             // 这一帧还没收到 Marker，后面应该还有包
	damaged    bool             // 这一帧已经坏了（丢包或超大），再怎么收也不能用了
}

// decode 吃进一个 RTP 包，问“这一帧齐了吗”：齐了返回整帧的 NAL，没齐返回 nil。
//
// 满帧的判定就是 Marker 位：一帧最后一个包把它置 1。中间任何一包丢了，
// 序号就对不上（不等于上一包序号 +1），这种帧直接标记损坏、整帧丢弃。
// 原因很现实：200 个包拼一帧，缺一块 H.264 根本解不出来，硬解只会花屏，
// 还会污染后面依赖它的 P 帧，不如少一帧。
func (d *h264AccessUnits) decode(packet *rtp.Packet) ([][]byte, error) {
	continuing := d.unfinished && packet.Timestamp == d.timestamp
	if !continuing {
		if d.unfinished || d.damaged {
			*d.nalus = rtph264.Decoder{PacketizationMode: d.nalus.PacketizationMode}
		}
		d.au, d.size, d.damaged = nil, 0, false
	}
	missing := continuing && packet.SequenceNumber != d.lastSeq+1
	d.timestamp, d.lastSeq, d.unfinished = packet.Timestamp, packet.SequenceNumber, !packet.Marker
	if d.damaged {
		return nil, nil
	}
	if missing {
		d.damaged = true
		return nil, fmt.Errorf("H.264 帧内缺少 RTP 包")
	}

	// gortsplib v4 的整帧解包最多接收 25 个 NAL。实机的 x264 关键帧切片更多，
	// 因此复用库重组单个 RTP 载荷及分片，再用原始 Marker 收齐整帧。
	naluPacket := *packet
	naluPacket.Marker = true
	nalus, err := d.nalus.Decode(&naluPacket)
	if err != nil {
		if errors.Is(err, rtph264.ErrMorePacketsNeeded) && !packet.Marker {
			return nil, nil
		}
		d.damaged = true
		return nil, err
	}
	for _, nalu := range nalus {
		d.size += 4 + len(nalu)
	}
	if d.size > h264.MaxAccessUnitSize || len(d.au)+len(nalus) > maxNALUsPerFrame {
		d.damaged = true
		return nil, fmt.Errorf("H.264 帧超出解包大小限制")
	}
	d.au = append(d.au, nalus...)
	if !packet.Marker {
		return nil, nil
	}
	return d.au, nil
}
