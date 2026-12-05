package sloth

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w6xian/sloth/v4/logger"
)

var errBenchEcho = errors.New("unexpected echo response")

// 端到端 RPC 吞吐基准：真实 WS 连接 + 完整编解码链路（客户端 → 服务端 → 客户端）。
// 用于观察热路径优化（手写 JSON 编码、分片名查表、分桶键零分配、对象池）的整体收益。

// startBenchEnv 启动真实 WS 服务端与已连接的客户端。
func startBenchEnv(b *testing.B) (ctx context.Context, cli *Connect) {
	b.Helper()
	// 连接关闭/重连必然产生 ERROR 日志，会插在 benchmark 输出里并把计时打乱
	logger.SetOutput(io.Discard)
	b.Cleanup(func() { logger.SetOutput(os.Stderr) })

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)

	svr := ServerConn(DefaultServer())
	if err := svr.Register("v1", &echoService{}, "echo service"); err != nil {
		cancel()
		b.Fatalf("register err: %v", err)
	}
	if err := svr.Listen(ctx, "ws", "127.0.0.1:0"); err != nil {
		cancel()
		b.Fatalf("listen err: %v", err)
	}
	addr := svr.listeners[0].Listener.Addr().String()
	go svr.Serve()
	waitServerReady(b, ctx, addr)

	cli = ClientConn(DefaultClient())
	cli.Option.KeepAlive = false
	go cli.Dial(ctx, "ws", addr)
	waitClientReady(b, ctx, cli)

	b.Cleanup(func() {
		cli.Close()
		svr.Close()
		cancel()
	})
	return ctx, cli
}

// benchCall deliberately does not retry: one iteration must be one RPC.
func benchCall(ctx context.Context, cli *Connect, method string, args ...interface{}) ([]byte, error) {
	return cli.server.Call(ctx, method, args...)
}

// BenchmarkRPCRoundTrip compares the same echo payload across transports.
func BenchmarkRPCRoundTrip(b *testing.B) {
	logger.SetOutput(io.Discard)
	b.Cleanup(func() { logger.SetOutput(os.Stderr) })
	for _, network := range []string{WS, TCP, QUIC, KCP} {
		b.Run(network, func(b *testing.B) {
			for _, size := range []int{32, 1024, 32 * 1024} {
				payload := strings.Repeat("x", size)
				for _, mode := range []string{"serial", "parallel"} {
					b.Run(mode+"/"+strconv.Itoa(size)+"B", func(b *testing.B) {
						ctx, _, cli := startRPCPair(b, network, &echoService{}, false)
						call := func() error {
							resp, err := cli.server.Call(ctx, "v1.Echo", payload)
							if err != nil {
								return err
							}
							if string(resp) != payload {
								return errBenchEcho
							}
							return nil
						}
						if err := call(); err != nil {
							b.Fatalf("warm-up: %v", err)
						}
						b.ReportAllocs()
						b.SetBytes(int64(size))
						if mode == "serial" {
							for b.Loop() {
								if err := call(); err != nil {
									b.Fatal(err)
								}
							}
							return
						}
						var failed atomic.Bool
						b.ResetTimer()
						b.RunParallel(func(pb *testing.PB) {
							for pb.Next() {
								if !failed.Load() {
									if err := call(); err != nil && failed.CompareAndSwap(false, true) {
										b.Error(err)
									}
								}
							}
						})
						b.StopTimer()
					})
				}
			}
		})
	}
}

// BenchmarkRPCReconnect measures a deliberately closed local channel. Its
// steady-state result is independent of the backoff wait measured here.
func BenchmarkRPCReconnect(b *testing.B) {
	logger.SetOutput(io.Discard)
	b.Cleanup(func() { logger.SetOutput(os.Stderr) })
	for _, network := range []string{WS, TCP, QUIC, KCP} {
		b.Run(network, func(b *testing.B) {
			ready := make(chan io.Closer, 2)
			var untilReady, untilReply time.Duration
			for b.Loop() {
				// Independent disruptions: do not benchmark an ever-growing
				// exponential series of synthetic failures across iterations.
				b.StopTimer()
				_, svr, cli := startRPCPair(b, network, &echoService{}, true, trackRPCReady(network, ready))
				ch := waitRPCGeneration(b, ready)
				warmCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
				_, err := cli.server.Call(warmCtx, "v1.Echo", "warm-up")
				stop()
				if err != nil {
					b.Fatal(err)
				}
				ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
				b.StartTimer()
				begin := time.Now()
				err = ch.Close()
				if err != nil {
					done()
					b.Fatal(err)
				}
				_ = waitRPCGeneration(b, ready)
				untilReady += time.Since(begin)
				res, err := cli.server.Call(ctx, "v1.Echo", "recovered")
				untilReply += time.Since(begin)
				b.StopTimer()
				done()
				if err != nil || string(res) != "recovered" {
					b.Fatalf("recovery echo = %q, %v", res, err)
				}
				_ = cli.Close()
				_ = svr.Close()
				b.StartTimer()
			}
			b.ReportMetric(float64(untilReady.Microseconds())/float64(b.N), "us/ready")
			b.ReportMetric(float64(untilReply.Microseconds())/float64(b.N), "us/first-reply")
		})
	}
}

// 串行调用：单连接单协程的往返延迟与分配
func BenchmarkWsCallSerial(b *testing.B) {
	ctx, cli := startBenchEnv(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := benchCall(ctx, cli, "v1.Hello", "world")
		if err != nil {
			b.Fatalf("call err: %v", err)
		}
		if string(resp) != "hello:world" {
			b.Fatalf("unexpected resp: %q", resp)
		}
	}
}

// 并发调用：多协程共享同一连接（贴近线上真实负载）
func BenchmarkWsCallParallel(b *testing.B) {
	ctx, cli := startBenchEnv(b)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := benchCall(ctx, cli, "v1.Add", 1, 2); err != nil {
				b.Errorf("call err: %v", err)
				return
			}
		}
	})
}

// 不同 payload 大小下的吞吐（1KB / 32KB，32KB 会触发分片发送与重组）
func BenchmarkWsCallPayload(b *testing.B) {
	for _, size := range []int{1024, 32 * 1024} {
		payload := strings.Repeat("x", size)
		b.Run(byteSizeLabel(size), func(b *testing.B) {
			ctx, cli := startBenchEnv(b)
			b.ReportAllocs()
			b.SetBytes(int64(size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp, err := benchCall(ctx, cli, "v1.Echo", payload)
				if err != nil {
					b.Fatalf("call err: %v", err)
				}
				if len(resp) != size {
					b.Fatalf("resp len = %d, want %d", len(resp), size)
				}
			}
		})
	}
}

func byteSizeLabel(n int) string {
	switch {
	case n >= 1024*1024:
		return "MB"
	case n >= 1024:
		return "KB" + itoaLabel(n/1024)
	default:
		return "B" + itoaLabel(n)
	}
}

func itoaLabel(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
