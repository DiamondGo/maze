package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"maze/internal/nodeapi"
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func free(t testing.TB) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// chain 建好 客户端 → 出口转发器 → 入口转发器 → 服务端 的链路，返回两个转发器和客户端应连接的端口。
// serve 为 nil 表示服务端没有启动。
func chain(t testing.TB, bind string, serve func(*net.TCPConn)) (out, in *forwarder, port int) {
	app, mid, port := free(t), free(t), free(t)
	in, err := listen(nodeapi.Forward{In: []nodeapi.In{{Port: mid, To: app}}})
	must(t, err)
	out, err = listen(nodeapi.Forward{Out: []nodeapi.Out{{Port: port, To: fmt.Sprintf("127.0.0.1:%d", mid)}}})
	must(t, err)
	t.Cleanup(func() { // 端口关掉就行，不等连接
		for _, l := range append(in.lns, out.lns...) {
			l.SetDeadline(time.Now())
		}
	})
	if serve != nil {
		l, err := net.Listen("tcp", net.JoinHostPort(bind, fmt.Sprint(app)))
		must(t, err)
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go serve(c.(*net.TCPConn))
			}
		}()
	}
	return out, in, port
}

func connect(t testing.TB, host string, port int) *net.TCPConn {
	c, err := net.Dial("tcp", net.JoinHostPort(host, fmt.Sprint(port)))
	must(t, err)
	c.SetDeadline(time.Now().Add(20 * time.Second))
	return c.(*net.TCPConn)
}

// 客户端先说完再等回答，回答在它关闭写方向之后才产生。数据量超过所有缓冲区。
func TestForwardHalfClose(t *testing.T) {
	t.Parallel()
	for _, h := range []struct{ server, client string }{{"127.0.0.1", "127.0.0.1"}, {"127.0.0.1", "::1"}, {"::1", "127.0.0.1"}, {"0.0.0.0", "127.0.0.1"}} {
		_, _, port := chain(t, h.server, func(c *net.TCPConn) {
			defer c.Close()
			s := sha256.New()
			io.Copy(s, c)
			c.Write(s.Sum(nil))
		})
		data := make([]byte, 20<<20)
		rand.NewChaCha8([32]byte{1}).Read(data)
		c := connect(t, h.client, port)
		_, err := c.Write(data)
		must(t, err)
		must(t, c.CloseWrite())
		got, err := io.ReadAll(c)
		want := sha256.Sum256(data)
		if err != nil || !bytes.Equal(got, want[:]) {
			t.Errorf("%v：%x %v", h, got, err)
		}
		c.Close()
	}
}

// 服务端没启动时，客户端要看到错误，不能是"成功但没有内容"。
func TestForwardRefused(t *testing.T) {
	t.Parallel()
	_, _, port := chain(t, "", nil)
	c := connect(t, "127.0.0.1", port)
	if b, err := io.ReadAll(c); !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("得到 %q %v，应为连接被重置", b, err)
	}
}

// 服务端异常断开时，之前发出的数据要收到，然后是错误。
func TestForwardReset(t *testing.T) {
	t.Parallel()
	_, _, port := chain(t, "127.0.0.1", func(c *net.TCPConn) {
		c.Write([]byte("half"))
		time.Sleep(100 * time.Millisecond)
		reset(c)
	})
	c := connect(t, "127.0.0.1", port)
	if b, err := io.ReadAll(c); string(b) != "half" || !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("得到 %q %v", b, err)
	}
}

// 客户端断开后，服务端要知道，转发器不能留下连接。
func TestForwardClientGone(t *testing.T) {
	t.Parallel()
	gone := make(chan error, 1)
	out, in, port := chain(t, "127.0.0.1", func(c *net.TCPConn) {
		c.Write([]byte("hi"))
		_, err := io.ReadAll(c)
		c.Close()
		gone <- err
	})
	c := connect(t, "127.0.0.1", port)
	io.ReadFull(c, make([]byte, 2))
	reset(c)
	select {
	case err := <-gone:
		if !errors.Is(err, syscall.ECONNRESET) {
			t.Errorf("服务端看到 %v，应为连接被重置", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("服务端一直不知道客户端断开了")
	}
	for _, f := range []*forwarder{out, in} {
		start := time.Now()
		if f.drain(); time.Since(start) > time.Second {
			t.Error("还有没结束的连接")
		}
	}
}

// 应用写完就退出，随后转发器收到 SIGTERM：对方读得很慢也要收到全部数据。
func TestForwardDrain(t *testing.T) {
	t.Parallel()
	const size = 30 << 20
	got := make(chan int64, 1)
	out, _, port := chain(t, "127.0.0.1", func(c *net.TCPConn) {
		time.Sleep(500 * time.Millisecond)
		n, _ := io.Copy(io.Discard, c)
		got <- n
		time.Sleep(time.Hour) // 不关闭自己这一侧
	})
	c := connect(t, "127.0.0.1", port)
	go func() {
		c.Write(make([]byte, size))
		c.Close()
	}()
	time.Sleep(50 * time.Millisecond) // 这时数据还堵在路上
	start := time.Now()
	out.drain()
	if d := time.Since(start); d < 300*time.Millisecond || d > 4*time.Second {
		t.Errorf("用了 %v：应当等数据送完，但不等对方关闭", d)
	}
	select {
	case n := <-got:
		if n != size {
			t.Errorf("收到 %d 字节，应为 %d", n, size)
		}
	case <-time.After(time.Second):
		t.Error("数据没有送完")
	}
	if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
		c.Close()
		t.Error("停止之后不应再接受连接")
	}
}

// 刚连上、还没被接受的连接也不能丢。
func TestForwardDrainBacklog(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	n := 0
	out, _, port := chain(t, "127.0.0.1", func(c *net.TCPConn) {
		b, _ := io.ReadAll(c)
		mu.Lock()
		n += len(b)
		mu.Unlock()
		c.Close()
	})
	for range 200 {
		c := connect(t, "127.0.0.1", port)
		c.Write([]byte("x"))
		c.Close()
	}
	out.drain()
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		mu.Lock()
		got := n
		mu.Unlock()
		if got == 200 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("200 个连接只送到 %d 个", got)
		}
	}
}

// 大量并发连接，互不串线。
func TestForwardConcurrent(t *testing.T) {
	t.Parallel()
	_, _, port := chain(t, "127.0.0.1", func(c *net.TCPConn) { io.Copy(c, c); c.Close() })
	var wg sync.WaitGroup
	for i := range 300 {
		wg.Go(func() {
			c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(20 * time.Second))
			r := rand.New(rand.NewPCG(uint64(i), 0))
			for range 20 {
				msg := bytes.Repeat([]byte{byte(r.Uint32())}, 1+r.IntN(5000))
				got := make([]byte, len(msg))
				go c.Write(msg)
				if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, msg) {
					t.Errorf("连接 %d：%v", i, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkForward(b *testing.B) {
	_, _, port := chain(b, "127.0.0.1", func(c *net.TCPConn) { io.Copy(c, c); c.Close() })
	b.Run("round-trip", func(b *testing.B) {
		c := connect(b, "127.0.0.1", port)
		buf := make([]byte, 100)
		for b.Loop() {
			c.Write(buf)
			io.ReadFull(c, buf)
		}
	})
}
