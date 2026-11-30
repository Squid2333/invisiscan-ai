package ingest

import (
	"testing"

	"github.com/bluenviron/gortsplib/v4/pkg/format/rtph264"
	"github.com/pion/rtp"
)

func TestH264AccessUnits(t *testing.T) {
	assembler := h264AccessUnits{nalus: &rtph264.Decoder{PacketizationMode: 1}}
	t.Run("一帧超过库默认的 25 个切片", func(t *testing.T) {
		for i := 0; i < 32; i++ {
			pkt := &rtp.Packet{Header: rtp.Header{
				SequenceNumber: uint16(65530 + i), Timestamp: 90000, Marker: i == 31,
			}, Payload: []byte{0x65, 0x88, byte(i)}}
			au, err := assembler.decode(pkt)
			if err != nil {
				t.Fatal(err)
			}
			if i != 31 && len(au) != 0 {
				t.Fatalf("切片 %d 提前输出", i)
			}
			if i == 31 && (len(au) != 32 || au[0][2] != 0 || au[31][2] != 31) {
				t.Fatalf("输出帧切片不完整: %v", au)
			}
		}
	})
	t.Run("丢失片内 RTP 包不影响下一个完整帧", func(t *testing.T) {
		pkt := rtp.Packet{Header: rtp.Header{
			SequenceNumber: 30, Timestamp: 93000,
		}, Payload: []byte{0x61, 0x88}}
		if _, err := assembler.decode(&pkt); err != nil {
			t.Fatal(err)
		}
		pkt.SequenceNumber += 2
		pkt.Marker = true
		if au, err := assembler.decode(&pkt); err == nil || len(au) != 0 {
			t.Fatalf("应丢弃缺包的帧: %v %v", au, err)
		}
		pkt.Timestamp += 3000
		pkt.SequenceNumber++
		if au, err := assembler.decode(&pkt); err != nil || len(au) != 1 {
			t.Fatalf("下一完整帧应正常输出: %v %v", au, err)
		}
	})
	t.Run("上一帧缺少结束标记时不会换错 RTP 时间", func(t *testing.T) {
		first := rtp.Packet{Header: rtp.Header{SequenceNumber: 34, Timestamp: 99000}, Payload: []byte{0x61, 1}}
		next := rtp.Packet{Header: rtp.Header{SequenceNumber: 35, Timestamp: 102000, Marker: true}, Payload: []byte{0x61, 2}}
		if au, err := assembler.decode(&first); err != nil || len(au) != 0 {
			t.Fatalf("不完整帧应暂缓输出: %v %v", au, err)
		}
		if au, err := assembler.decode(&next); err != nil || len(au) != 1 || au[0][1] != 2 {
			t.Fatalf("只应输出新帧对应的切片: %v %v", au, err)
		}
	})
}
