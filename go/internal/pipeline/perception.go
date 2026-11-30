package pipeline

import (
	"context"
	"fmt"

	invisiscanv1 "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// perceptionStream 在 gRPC 流外面多包一层，把建流时收到的 SessionReady 一起带回来。
//
// 为什么不直接返回流：调度器要拿 ready 里的“生效配置 + 模型标识”做校验
// （stream_id 对不对、检测/深度模型有没有报名字），这些信息只在这一条回包里出现过一次。
type perceptionStream struct {
	invisiscanv1.PerceptionService_PerceiveClient
	ready *invisiscanv1.SessionReady
}

// NewPerceptionConnection 建一条 gRPC 连接，并把收发消息的上限一起设好。
//
// 上限必须按配置来：一帧 1440×2560 的 BGR 图约 11 MB，gRPC 默认 4 MB 直接被拒。
// 明文（insecure）是因为感知服务跑在本机或内网，没有 TLS 需求。
func NewPerceptionConnection(target string, maxMessageBytes int) (*grpc.ClientConn, error) {
	return grpc.NewClient(target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessageBytes), grpc.MaxCallSendMsgSize(maxMessageBytes)),
	)
}

// openPerception 建一条感知会话，顺序不能乱，一共三步：
//
//  1. 用 WaitForReady 建流：容器刚起来时可能还没在监听，普通建流会直接失败；
//  2. 先发 SessionConfig：服务端规定协议里第一件事必须是配置，否则后续帧一律拒绝；
//  3. 等第一个回包，且必须是 SessionReady——收到别的说明协议走偏了，直接报错。
//
// 这样“建流成功”就等价于“服务端已经认下这个 stream_id 并给出生效配置”，
// 后面发帧时不用再猜对方准备好没有。
func openPerception(ctx context.Context, client invisiscanv1.PerceptionServiceClient, streamID string) (*perceptionStream, error) {
	stream, err := client.Perceive(ctx, grpc.WaitForReady(true))
	if err != nil {
		return nil, fmt.Errorf("open perception stream: %w", err)
	}
	if err := stream.Send(&invisiscanv1.PerceiveRequest{Payload: &invisiscanv1.PerceiveRequest_Config{
		Config: &invisiscanv1.SessionConfig{StreamId: streamID},
	}}); err != nil {
		return nil, fmt.Errorf("send perception config: %w", err)
	}
	response, err := stream.Recv()
	if err != nil {
		return nil, fmt.Errorf("receive perception ready: %w", err)
	}
	ready := response.GetReady()
	if ready == nil {
		return nil, fmt.Errorf("first perception response was not SessionReady")
	}
	return &perceptionStream{PerceptionService_PerceiveClient: stream, ready: ready}, nil
}

// frameMessage 把一帧包成请求消息。单独拆出来，是为了让调度器能先量出这条消息的字节数
// （proto.Size），超过配置上限就在本地拦掉，不必等 gRPC 报错。
func frameMessage(frame *invisiscanv1.FrameRequest) *invisiscanv1.PerceiveRequest {
	return &invisiscanv1.PerceiveRequest{Payload: &invisiscanv1.PerceiveRequest_Frame{Frame: frame}}
}

// perceiveFrame 是“发一帧、拿一帧结果”的语义化名字，内部就是 exchangeFrame。
// 保留它是因为调用方（mock 回放和真实流调度）心智上想的就是“发一帧”，不想看见请求包装。
func perceiveFrame(stream invisiscanv1.PerceptionService_PerceiveClient, frame *invisiscanv1.FrameRequest) (*invisiscanv1.FrameResult, error) {
	return exchangeFrame(stream, frameMessage(frame))
}

// exchangeFrame 发一帧并取回结果。回包的 frame_seq 或 frame_time 与请求不一致说明流已
// 错位，这里按协议错误处理，不做容忍。
func exchangeFrame(stream invisiscanv1.PerceptionService_PerceiveClient, request *invisiscanv1.PerceiveRequest) (*invisiscanv1.FrameResult, error) {
	frame := request.GetFrame()
	if err := stream.Send(request); err != nil {
		return nil, fmt.Errorf("send frame %d: %w", frame.FrameSeq, err)
	}
	response, err := stream.Recv()
	if err != nil {
		return nil, fmt.Errorf("receive frame %d: %w", frame.FrameSeq, err)
	}
	result := response.GetResult()
	if result == nil || result.FrameSeq != frame.FrameSeq || !result.FrameTime.AsTime().Equal(frame.FrameTime.AsTime()) {
		return nil, fmt.Errorf("unexpected perception response for frame %d", frame.FrameSeq)
	}
	return result, nil
}
