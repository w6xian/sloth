package wsocket

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/w6xian/sloth/v4/bucket"
	"github.com/w6xian/sloth/v4/decoder/fn"
	"github.com/w6xian/sloth/v4/decoder/frame"
	"github.com/w6xian/sloth/v4/nrpc"

	"github.com/gorilla/websocket"
	"github.com/w6xian/tlv"
)

// tlvMu 串行化对 tlv 库的调用。
//
// tlv 库本身不是并发安全的：newOption() 返回的是一个**全局共享**的 option 对象，
// 并且会往它的 encoder 字段里写（vendor/github.com/w6xian/tlv/option.go:32-36）。
// 多个 readPump goroutine 同时解析会数据竞争，还会互相污染编码状态。
// 依赖库改不了，只能在调用侧用一把锁把它串行起来。
var tlvMu sync.Mutex

// tlvValue 解出 TLV 帧的 Value 段。
//
// 两件事要兜住：
//  1. tlv 是外部库，Deserialize 对畸形输入会 panic（slice 越界）→ 转成 error；
//  2. tlv 库有共享状态，并发调用有数据竞争 → 走 tlvMu 串行化。
// 报文来自网络，解密/分片重组后仍可能是任意字节，失败一律按"不是 TLV 帧"
// 处理（原样透传），而不是把进程打挂。
func tlvValue(b []byte) (v []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			v, err = nil, fmt.Errorf("tlv decode panic: %v", r)
		}
	}()
	// fast-path：本框架的 FN 帧自带 magic，绝不可能是 TLV 帧。
	// 绝大多数入站消息都是 FN 帧，先判掉可以避开下面那把全局锁。
	if fn.HasMagic(b) {
		return nil, errors.New("not a tlv frame")
	}
	if len(b) < 2 {
		return nil, errors.New("too short for a tlv frame")
	}
	tlvMu.Lock()
	defer tlvMu.Unlock()
	f, e := tlv.Deserialize(b)
	if e != nil {
		return nil, e
	}
	return f.Value(), nil
}

// maxReassembleSize 分片重组后消息体的字节上限。
//
// dataSize 直接来自报文（frame 的 S 字段），若不设上限，一个声明几 GB 长度的
// 分片头会让下面的 make 一次性申请巨额内存（32 位平台上 uint32→int 还会溢出
// 成负数）。真实业务消息不会到这个量级，超限即判定为非法报文。
const maxReassembleSize = 64 << 20 // 64MB

const (
	TextMessage   = 0x1 // 文本数据消息
	BinaryMessage = 0x2 // 二进制数据消息
	CloseMessage  = 0x8 // 关闭控制消息
	PingMessage   = 0x9 // ping控制消息
	PongMessage   = 0xA // pong控制消息
)

// bucketKey 把 userId 格式化为分桶键。
//
// 热路径（每次 RPC 调用、每次广播都要算一次分桶）：原实现用 fmt.Sprintf("%d", id)
// + []byte(...) 转换，每次至少两次堆分配。int64 十进制最多 20 字符，
// 用栈上定长数组 + strconv.AppendInt 可做到零分配。
func bucketKey(id int64) []byte {
	var buf [20]byte
	return strconv.AppendInt(buf[:0], id, 10)
}

// GetBucket 保留原签名，分桶规则统一委托给 bucket.Pick（所有传输共用）。
func GetBucket(ctx context.Context, buckets []*bucket.Bucket, id int64) *bucket.Bucket {
	return bucket.Pick(buckets, id)
}

var ids int32 = 0

// sliceNames 预生成的 "00".."99"，避免每次发送都 fmt.Sprintf 分配字符串。
var sliceNames = func() (t [100]string) {
	for i := 0; i < 100; i++ {
		t[i] = string([]byte{byte('0' + i/10), byte('0' + i%10)})
	}
	return
}()

func getSliceName() string {
	n := atomic.AddInt32(&ids, 1)
	if n > 99 {
		atomic.StoreInt32(&ids, 0)
		n = 0
	}
	return sliceNames[n]
}

// 分块发送数据
func slicesTextSend(n string, conn *websocket.Conn, data []byte, sliceSize int) error {
	const maxFragments, maxFragmentSize = 255, 0xFFFF
	if len(data) > maxFragments*maxFragmentSize {
		return fmt.Errorf("message requires more than %d websocket fragments", maxFragments)
	}
	// 分片计数在线上只有一个字节。必要时增大片长，避免静默回绕。
	size := max(clampSliceSize(sliceSize), (len(data)+maxFragments-1)/maxFragments)
	total := max(1, (len(data)+size-1)/size)
	buf := make([]byte, 0, 64+base64.StdEncoding.EncodedLen(min(size, len(data))))
	for i := 0; i < total; i++ {
		start, end := i*size, min((i+1)*size, len(data))
		buf = frame.AppendSliceJSON(buf[:0], frame.DataSlice{
			P: frame.TextMessage,
			N: n,
			T: byte(total),
			I: byte(i),
			S: uint32(len(data)),
			D: data[start:end],
		})
		if err := conn.WriteMessage(websocket.TextMessage, buf); err != nil {
			return err
		}
	}
	return nil
}

// clampSliceSize 与 frame.Split 内部的分片上限保持一致（[1024,65535]）。
func clampSliceSize(sliceSize int) int {
	if sliceSize < 1024 {
		return 1024
	}
	if sliceSize > 0xFFFF {
		return 0xFFFF
	}
	return sliceSize
}

// receiveMessage 收一条完整消息：先按分片帧解析，不是分片帧则**原样返回**。
//
// 分片不是强制的门槛。sloth 从设计上就允许别的协议搭在同一条连接上：
// 不是本协议（FN 帧）的数据不进 RPC，原样交给 handler.OnData。分片层是后来
// 才加的（为的是大消息分片），加的时候把"首帧必须解析成分片"变成了硬性
// 前置条件——解析失败直接报错丢弃，等于把这条"保留协议"通道掐死了：
// 用户自己协议的字节永远到不了 OnData。
//
// 所以这里恢复老语义，并划清边界：
//   - 首帧解析不出来 = 不是分片帧 → 原样透传，由 dispatch 判定去向
//     （FN 帧走 RPC，其余走 OnData）；
//   - 首帧一旦解析成功，就说明对端确实在用分片协议，后续分片出错是**真错误**，
//     不再退回透传——否则半个分片会被当成完整业务数据交给 OnData。
func receiveMessage(conn nrpc.IReadConn, messageType byte, message []byte) ([]byte, error) {
	sc, err := frame.FromType(message, messageType)
	if err != nil || sc.P&0x3F != messageType {
		// 不是分片帧：不做任何改写，交给下游按协议判定
		return message, nil
	}
	if sc.T == 0 || sc.I != 0 {
		return nil, errors.New("invalid first websocket fragment")
	}
	limit := maxReassembleSize
	if messageType == TextMessage {
		if sc.S > maxReassembleSize {
			return nil, fmt.Errorf("message size %d exceeds limit %d", sc.S, maxReassembleSize)
		}
		limit = int(sc.S)
	}
	if len(sc.D) > limit || (sc.T == 1 && messageType == TextMessage && len(sc.D) != limit) {
		return nil, errors.New("websocket fragment length mismatch")
	}
	if sc.T == 1 {
		return sc.D, nil
	}

	// 文本分片声明总长度，二进制分片只声明本片长度；两者都限制实际累计字节。
	initialCap := min(limit, max(len(sc.D), min(int(sc.S), 64<<10)))
	data := append(make([]byte, 0, initialCap), sc.D...)
	for next := 1; next < int(sc.T); next++ {
		msgType, message, err := conn.ReadMessage()
		if err != nil {
			return nil, err
		}
		if msgType != int(messageType) {
			return nil, errors.New("websocket fragment type changed")
		}

		slices, err := frame.FromType(message, byte(msgType))
		if err != nil {
			return nil, err
		}

		if slices.P&0x3F != messageType || slices.N != sc.N || slices.T != sc.T || int(slices.I) != next {
			return nil, errors.New("websocket fragment sequence mismatch")
		}
		if len(slices.D) > limit-len(data) || (messageType == TextMessage && slices.S != sc.S) {
			return nil, errors.New("websocket fragment length mismatch")
		}
		data = append(data, slices.D...)
	}
	if messageType == TextMessage && len(data) != limit {
		return nil, errors.New("websocket message length mismatch")
	}
	return data, nil
}
