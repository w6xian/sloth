package stream

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/w6xian/sloth/v4/bucket"
	"github.com/w6xian/sloth/v4/logger"
	"github.com/w6xian/sloth/v4/message"
	"github.com/w6xian/sloth/v4/metrics"
	"github.com/w6xian/sloth/v4/nrpc"
	"github.com/w6xian/sloth/v4/types/auth"
	"github.com/w6xian/sloth/v4/types/trpc"
)

// DefaultQueueSize 每条连接各队列的默认容量（与 wsocket 一致）。
const DefaultQueueSize = 10

var (
	// ErrConnClosed 连接已关闭：对已关闭的连接发起 RPC / Push 时返回它，
	// 调用方可用 errors.Is 判定后决定要不要重建连接。
	ErrConnClosed = errors.New("connection closed")
	// ErrQueueFull 待发队列已满（对端消费不过来）。
	ErrQueueFull = errors.New("queue full")
)

// Metrics 读写泵需要的两个计数器。
//
// 指标命名由各传输自己决定（tcp 注册 sloth_tcp_*、quic 注册 sloth_quic_*），
// 这里只要求结构：把 counter 传进来，泵负责在对应时机自增。
// 之所以不在这里直接注册，是因为同一种传输的服务端与客户端各有一组指标，
// 名字必须带传输名才不会撞。
type Metrics struct {
	PumpRecovers *metrics.Counter
	FrameErrors  *metrics.Counter
}

// Channel 一条字节流连接（TCP 连接 / QUIC stream 都用它）。
// 服务端与客户端共用：两端都是"读帧 → dispatch / 写队列 → 写帧"，
// 差异只在入站分发与身份语义。
type Channel struct {
	nrpc.RpcChannel

	conn     net.Conn
	bcast    chan *message.Msg
	done     chan struct{}
	doneOnce sync.Once
	closed   atomic.Bool
	// head 本连接复用的帧头缓冲（ReadFrame 用）
	head headBuf
	// reader 带缓冲的读端：减少小帧场景下的 read 系统调用
	reader *bufio.Reader

	// bucket 链表字段（仅服务端语义；客户端恒为空）
	_room   *bucket.Room
	_next   bucket.IChannel
	_prev   bucket.IChannel
	_userId int64
	_sign   string
	// localAuth 客户端侧身份，与上面那组服务端语义字段分开存，互不覆盖。
	// 指针用 atomic：
	// 写发生在业务调用 SetAuthInfo 的 goroutine，读发生在服务端反调客户端方法
	// 的读循环 goroutine——两边并发，普通字段就是数据竞争。
	// 见 SetLocalAuth 的注释：它决定"客户端方法里的 GetAuthInfo 能不能用"。
	localAuth atomic.Pointer[auth.AuthInfo]

	errHandler func(err error)
	queueSize  int
}

// NewChannel 在一条 net.Conn 上建通道。conn 可以是 TCP 连接，
// 也可以是 QUIC 的一条 stream——只要有 net.Conn 语义即可。
func NewChannel(connect trpc.ICallRpc, conn net.Conn, ip string, queueSize int) *Channel {
	if queueSize <= 0 {
		queueSize = DefaultQueueSize
	}
	ch := new(Channel)
	ch.Connect = connect
	ch.conn = conn
	ch.PAddr = ip
	ch.PWriteWait = 10 * time.Second
	ch.PReadWait = 10 * time.Second
	ch.bcast = make(chan *message.Msg, queueSize)
	ch.PRpcCaller = make(chan []byte, queueSize)
	ch.PRpcBacker = make(chan []byte, queueSize)
	ch.PSend = make(chan *message.Msg, queueSize)
	ch.done = make(chan struct{})
	ch.reader = bufio.NewReaderSize(conn, 4096)
	ch.queueSize = queueSize
	// 默认钩子不再打印：读循环已按"预期断开 / 真异常"分级打印，且带上了 trace 与 remote；
	// 这里既没有 ctx 也没有 remote，打印出来只会是 trace=- 的无上下文 ERROR
	// （与 wsocket readPump 曾经的问题一模一样：每次对端正常断开刷一条 ERR）。
	// 需要感知断连的业务用 OnError 注册自己的钩子，它对所有非本端主动关闭的错误都会被调用。
	ch.errHandler = func(err error) {}
	ch.InitCalls() // per-call 回包分发表：SendData 依赖，未初始化会直接失败
	return ch
}

func (ch *Channel) OnError(f func(err error)) { ch.errHandler = f }

func (ch *Channel) IsClosed() bool { return ch.closed.Load() }

func (ch *Channel) Next(n ...bucket.IChannel) bucket.IChannel {
	if len(n) > 0 {
		ch._next = n[0]
	}
	return ch._next
}

func (ch *Channel) Prev(p ...bucket.IChannel) bucket.IChannel {
	if len(p) > 0 {
		ch._prev = p[0]
	}
	return ch._prev
}

func (ch *Channel) Room(r ...*bucket.Room) *bucket.Room {
	if len(r) > 0 {
		ch._room = r[0]
	}
	return ch._room
}

func (ch *Channel) UserId(u ...int64) int64 {
	if len(u) > 0 {
		ch._userId = u[0]
	}
	return ch._userId
}

func (ch *Channel) Token(t ...string) string {
	if len(t) > 0 {
		ch._sign = t[0]
	}
	return ch._sign
}

func (ch *Channel) Logout() { ch._userId = 0 }

// GetAuthInfo 取身份：优先返回客户端侧身份（localAuth），没有再走服务端语义
// （身份由业务在登录 RPC 里通过 bucket.Put 写入）。
//
// 顺序不能反：客户端连接上 _userId 恒为 0，先判服务端语义会让客户端方法
// 永远拿到 "user id is 0"，而 ws 客户端的连接是自带身份的——同一个业务
// 方法在 ws 上正常、在 tcp / quic 上必然报错，这种不一致只能靠这里抹平。
func (ch *Channel) GetAuthInfo() (*auth.AuthInfo, error) {
	if a := ch.localAuth.Load(); a != nil {
		return a, nil
	}
	if ch._userId == 0 {
		return nil, errors.New("stream channel: user id is 0")
	}
	if ch._room == nil {
		return nil, errors.New("stream channel: room is nil")
	}
	if ch._sign == "" {
		return nil, errors.New("stream channel: sign is empty")
	}
	return &auth.AuthInfo{
		UserId: ch._userId,
		RoomId: ch._room.Id,
		Token:  ch._sign,
	}, nil
}

func (ch *Channel) SetAuthInfo(a *auth.AuthInfo) error {
	return errors.New("stream channel: server does not support set auth info")
}

// SetLocalAuth 写入客户端侧身份（SetAuthInfo 是服务端语义，客户端不能用它）。
//
// 为什么需要它：服务端反调客户端方法时，业务代码从 ctx 上取到的 channel 就是
// 这条连接。ws 客户端的连接（WsChannelClient）自带身份，GetAuthInfo 直接可用；
// stream 连接的身份却是服务端 bucket.Put 写进 _userId 的，客户端侧永远是 0。
// 不补这一步，"客户端方法里读自己的身份"这条代码在 ws 上通、在 tcp / quic 上
// 必报 "user id is 0"——换传输就换行为，正是本库要避免的事。
func (ch *Channel) SetLocalAuth(a *auth.AuthInfo) error {
	if a == nil {
		return errors.New("stream channel: nil auth info")
	}
	cp := *a // 存副本：调用方之后改自己的 AuthInfo 不会反向影响连接
	ch.localAuth.Store(&cp)
	return nil
}

// Push 投递一条推送消息（服务端广播 / 客户端上行都走这里）。
// 只入队，不直接写连接——写由 writePump 串行完成（net.Conn 不支持并发写）。
func (ch *Channel) Push(ctx context.Context, msg *message.Msg) error {
	if ch.closed.Load() {
		return fmt.Errorf("push on closed channel: %w", ErrConnClosed)
	}
	timer := time.NewTimer(ch.PWriteWait)
	defer timer.Stop()
	select {
	case ch.bcast <- msg:
		return nil
	case <-timer.C:
		return fmt.Errorf("push queue full: %w", ErrQueueFull)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (ch *Channel) Close() error {
	ch.doneOnce.Do(func() {
		ch.closed.Store(true)
		close(ch.done)
		ch.CloseCalls()
		if ch.conn != nil {
			_ = ch.conn.Close()
		}
	})
	return nil
}

// RunPump 启动读写泵，阻塞到连接结束。
//
// 读：按 FN 帧分帧 → 交给 dispatch（服务端是 HandleFn/业务钩子，客户端是回包分发）。
// 写：串行消费 bcast / PRpcCaller / PRpcBacker —— 单一写者，无需加锁。
func RunPump(ctx context.Context, ch *Channel, dispatch func(context.Context, []byte) error, m Metrics) {
	recoverPump := func() {
		if err := recover(); err != nil {
			if m.PumpRecovers != nil {
				m.PumpRecovers.Inc()
			}
			logger.Errorw(ctx, "stream pump recover", "err", err, "remote", ch.PAddr)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer ch.Close()
		defer recoverPump()
		writePump(ctx, ch)
	}()
	defer func() {
		// 读写任一侧停止都要关底层连接，让另一侧的阻塞 I/O 退出。
		_ = ch.Close()
		<-done
	}()
	defer recoverPump()
	readPump(ctx, ch, dispatch, m)
}

// readPump 读循环：分帧 + 分发。
func readPump(ctx context.Context, ch *Channel, dispatch func(context.Context, []byte) error, m Metrics) {
	for {
		frame, err := ReadFrame(ch.reader, ch.head[:])
		if err != nil {
			// 字节流没有 WebSocket 那样的 close 帧，断连原因只能从 err 本身分辨。
			// 不分类就会出现"每次客户端正常断开都刷一条 ERROR"（EOF 与超时是最常见的两种）。
			if errors.Is(err, net.ErrClosed) {
				// 本端主动 Close：正常退出路径，不打日志也不回调
				return
			}
			if isExpectedDisconnect(err) {
				logger.Infow(ctx, "stream conn closed", "err", err, "remote", ch.PAddr)
			} else {
				// magic 错 / length 超限 / 连接重置等：真异常
				logger.Errorw(ctx, "stream readPump failed", "err", err, "remote", ch.PAddr)
			}
			// 钩子对所有"非本端主动关闭"的错误保持生效：业务可能靠它触发重连或清理
			_ = ch.Close()
			if ch.errHandler != nil {
				ch.errHandler(err)
			}
			return
		}
		if err := dispatch(ctx, frame); err != nil {
			if m.FrameErrors != nil {
				m.FrameErrors.Inc()
			}
			logger.Warnw(ctx, "stream dispatch failed", "err", err, "remote", ch.PAddr)
		}
	}
}

// isExpectedDisconnect 报告一次读错误是否属于"预期断开"。
//
// 字节流传输（TCP / QUIC / KCP）没有 close 帧：对端正常下线在网络层就是 EOF，
// 长时间无数据就是读超时。这两种占了断连的绝大多数，按 ERROR 刷会淹掉真异常。
// 判定只看两件事——EOF 与 net.Error.Timeout()；其余（magic 错、length 超限、
// connection reset）都算真异常。
func isExpectedDisconnect(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// writePump 写循环：串行写出所有待发数据。
func writePump(ctx context.Context, ch *Channel) {
	for {
		select {
		case <-ch.done:
			return
		case <-ctx.Done():
			return
		case msg := <-ch.bcast:
			if err := ch.write(msg.MarshalJSONFast()); err != nil {
				return
			}
		case payload := <-ch.PRpcCaller:
			// 本端主动发起的 RPC 请求
			if err := ch.write(payload); err != nil {
				return
			}
		case payload := <-ch.PRpcBacker:
			// 对端 RPC 调用的回包
			if err := ch.write(payload); err != nil {
				return
			}
		case msg := <-ch.PSend:
			if msg == nil {
				continue
			}
			if err := ch.write(msg.MarshalJSONFast()); err != nil {
				return
			}
		}
	}
}

// write 写一帧并刷新。FN 帧自带 length，对端按它分帧。
func (ch *Channel) write(payload []byte) error {
	if len(payload) == 0 {
		return nil
	}
	if ch.PWriteWait > 0 {
		if err := ch.conn.SetWriteDeadline(time.Now().Add(ch.PWriteWait)); err != nil {
			return err
		}
	}
	_, err := ch.conn.Write(payload)
	return err
}

// ClientIP 从远端地址里取 IP（去掉端口）。
func ClientIP(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr.String()); err == nil {
		return host
	}
	return addr.String()
}
