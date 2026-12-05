package sloth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w6xian/sloth/v4/bucket"
	"github.com/w6xian/sloth/v4/errs"
	"github.com/w6xian/sloth/v4/option"
	"github.com/w6xian/sloth/v4/types"
	"github.com/w6xian/sloth/v4/types/trpc"
)

func TestWSCloseCancelsHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cli := ClientConn(DefaultClient())
	defer cli.Close()
	done := make(chan error, 1)
	go func() { done <- cli.Dial(context.Background(), WS, ln.Addr().String()) }()
	if tcp, ok := ln.(*net.TCPListener); ok {
		_ = tcp.SetDeadline(time.Now().Add(5 * time.Second))
	}
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var first [1]byte
	if _, err := io.ReadFull(conn, first[:]); err != nil {
		t.Fatalf("client did not start HTTP upgrade: %v", err)
	}
	if err := cli.Dial(context.Background(), WS, ln.Addr().String()); err == nil {
		t.Fatal("accepted a concurrent Dial")
	}
	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Dial error = %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending HTTP upgrade did not stop on Close")
	}
}

func startRPCPair(tb testing.TB, network string, service any, keepAlive bool, opts ...option.ConnectOption) (context.Context, *Connect, *Connect) {
	tb.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	tb.Cleanup(cancel)
	var serverOpts, clientOpts []ConnOption
	if network == QUIC || network == WSS {
		cert := selfSignedTLSForTest(tb)
		leaf, err := x509.ParseCertificate(cert.Certificates[0].Certificate[0])
		if err != nil {
			tb.Fatal(err)
		}
		roots := x509.NewCertPool()
		roots.AddCert(leaf)
		serverOpts = append(serverOpts, WithTLSConfig(cert))
		clientOpts = append(clientOpts, WithTLSConfig(&tls.Config{RootCAs: roots}))
	}
	svr := ServerConn(DefaultServer(), serverOpts...)
	if err := svr.Register("v1", service, "test service"); err != nil {
		tb.Fatal(err)
	}
	if err := svr.Listen(ctx, network, "127.0.0.1:0"); err != nil {
		tb.Fatal(err)
	}
	addr := svr.listeners[0].Listener.Addr().String()
	serveDone := make(chan error, 1)
	go func() { serveDone <- svr.Serve() }()
	tb.Cleanup(func() {
		_ = svr.Close()
		select {
		case <-serveDone:
		case <-time.After(5 * time.Second):
			tb.Error("server did not stop")
		}
	})

	cli := ClientConn(DefaultClient(), clientOpts...)
	cli.Option.KeepAlive = keepAlive
	tb.Cleanup(func() { _ = cli.Close() })
	if err := cli.Register("peer", &rpcTestProbe{}, "test client"); err != nil {
		tb.Fatal(err)
	}
	if network == WS || network == WSS {
		go func() { _ = cli.Dial(ctx, network, addr, opts...) }()
	} else if err := cli.Dial(ctx, network, addr, opts...); err != nil {
		tb.Fatal(err)
	}
	readyCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	waitClientReady(tb, readyCtx, cli)
	return ctx, svr, cli
}

type rpcTestProbe struct{}

func (*rpcTestProbe) Ping(context.Context) ([]byte, error) { return []byte("ok"), nil }

type rpcBlockingService struct {
	echoService
	started chan struct{}
	release chan struct{}
	peer    chan trpc.ICall
	calls   atomic.Int64
}

func (s *rpcBlockingService) Capture(ctx context.Context) ([]byte, error) {
	ch, ok := ctx.Value(ChannelKey).(trpc.ICall)
	if !ok {
		return nil, errors.New("missing server channel")
	}
	s.peer <- ch
	return []byte("ok"), nil
}

func (s *rpcBlockingService) Block(ctx context.Context) ([]byte, error) {
	if s.calls.Add(1) == 1 {
		close(s.started)
	}
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return []byte("ok"), nil
}

type rpcReadyStreams struct{ ready chan<- io.Closer }

func (h rpcReadyStreams) OnReady(_ context.Context, ch bucket.IChannel) error {
	return publishReady(h.ready, ch)
}
func (rpcReadyStreams) OnConnect(context.Context, string) error               { return nil }
func (rpcReadyStreams) OnData(context.Context, bucket.IChannel, []byte) error { return nil }
func (rpcReadyStreams) OnClose(context.Context, bucket.IChannel) error        { return nil }
func (rpcReadyStreams) OnError(context.Context, bucket.IChannel, error) error { return nil }

type rpcReadyWS struct{ ready chan<- io.Closer }

func (h rpcReadyWS) OnReady(_ context.Context, _ *http.Response, _ types.IConnRpc, ch types.IConnInfo) error {
	return publishReady(h.ready, ch)
}
func (rpcReadyWS) OnConnect(context.Context, *http.Response) error { return nil }
func (rpcReadyWS) OnData(context.Context, *http.Response, types.IConnRpc, types.IConnInfo, int, []byte) error {
	return nil
}
func (rpcReadyWS) OnClose(context.Context, *http.Response, types.IConnRpc, types.IConnInfo) error {
	return nil
}
func (rpcReadyWS) OnError(context.Context, *http.Response, types.IConnRpc, types.IConnInfo, error) error {
	return nil
}

func publishReady(dst chan<- io.Closer, ch any) error {
	closer, ok := ch.(io.Closer)
	if !ok {
		return errors.New("connection does not implement io.Closer")
	}
	select {
	case dst <- closer:
	default:
		return errors.New("too many connection generations")
	}
	return nil
}

func trackRPCReady(network string, ready chan<- io.Closer) option.ConnectOption {
	if network == WS || network == WSS {
		return option.WithClientHandleMessage(rpcReadyWS{ready: ready})
	}
	return option.WithTcpClientHandleMessage(rpcReadyStreams{ready: ready})
}

func waitRPCGeneration(tb testing.TB, ready <-chan io.Closer) io.Closer {
	tb.Helper()
	select {
	case ch := <-ready:
		return ch
	case <-time.After(5 * time.Second):
		tb.Fatal("no new connection")
		return nil
	}
}

func TestRPCReconnectDoesNotReplayPending(t *testing.T) {
	for _, network := range []string{WS, TCP, QUIC, KCP} {
		t.Run(network, func(t *testing.T) {
			service := &rpcBlockingService{
				started: make(chan struct{}), release: make(chan struct{}), peer: make(chan trpc.ICall, 1),
			}
			ready := make(chan io.Closer, 2)
			ctx, _, cli := startRPCPair(t, network, service, true, trackRPCReady(network, ready))
			defer close(service.release)
			old := waitRPCGeneration(t, ready)
			callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if _, err := cli.server.Call(callCtx, "v1.Capture"); err != nil {
				t.Fatal(err)
			}
			peer := <-service.peer
			if response, err := peer.Call(callCtx, nil, "peer.Ping"); err != nil || string(response) != "ok" {
				t.Fatalf("reverse RPC = %q, %v", response, err)
			}
			result := make(chan error, 1)
			go func() {
				_, err := cli.server.Call(callCtx, "v1.Block")
				result <- err
			}()
			select {
			case <-service.started:
			case <-callCtx.Done():
				t.Fatal("server did not enter the outstanding RPC")
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				if !errors.Is(err, errs.ErrConnClosed) {
					t.Fatalf("pending RPC error = %v, want connection closed", err)
				}
			case <-callCtx.Done():
				t.Fatal("pending RPC did not wake after close")
			}
			if next := waitRPCGeneration(t, ready); next == old {
				t.Fatal("reused the closed channel")
			}
			if response, err := cli.server.Call(callCtx, "v1.Echo", "after"); err != nil || string(response) != "after" {
				t.Fatalf("RPC after reconnect = %q, %v", response, err)
			}
			if got := service.calls.Load(); got != 1 {
				t.Fatalf("pending RPC executed %d times", got)
			}
		})
	}
}

func TestRPCClientCloseStopsConnection(t *testing.T) {
	for _, network := range []string{WS, WSS, TCP, QUIC, KCP} {
		t.Run(network, func(t *testing.T) {
			ctx, _, cli := startRPCPair(t, network, &echoService{}, true)
			if _, err := cli.server.Call(ctx, "v1.Echo", "before"); err != nil {
				t.Fatal(err)
			}
			transport := cli.server.getListen().(interface{ Ready() bool })
			if err := cli.Close(); err != nil {
				t.Fatal(err)
			}
			if transport.Ready() {
				t.Fatal("transport remains ready after Close")
			}
			callCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			if _, err := cli.server.Call(callCtx, "v1.Echo", "after"); err == nil {
				t.Fatal("RPC succeeded after Close")
			}
		})
	}
}

func TestWSRoundTripAboveDefaultFragmentCount(t *testing.T) {
	ctx, _, cli := startRPCPair(t, WS, &echoService{}, false)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	payload := strings.Repeat("x", 300<<10)
	res, err := cli.server.Call(ctx, "v1.Echo", payload)
	if err != nil || string(res) != payload {
		t.Fatalf("large echo returned %d of %d bytes: %v", len(res), len(payload), err)
	}
}
