package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"maze/internal/nodeapi"

	"golang.org/x/sys/unix"
)

const (
	dialTimeout  = 10 * time.Second
	flushTimeout = 5 * time.Second
)

// forward 是应用旁边的转发器，让应用之间像在同一台机器上那样用 127.0.0.1 互访。
//
// 它和应用用同一个用户、同一个网络空间，没有任何额外的权限：能连到哪里由网络策略决定，不由它决定。
// 所以应用就算控制了它，也得不到更多东西。
func forward(arg string) error {
	var cfg nodeapi.Forward
	if err := json.Unmarshal([]byte(arg), &cfg); err != nil {
		return err
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	f, err := listen(cfg)
	if err != nil {
		return err
	}
	// 全部端口都打开之后才报告就绪。抽象地址的 unix socket 属于网络空间，同一个 Pod 里都能连
	ready, err := net.Listen("unix", nodeapi.ForwardReady)
	if err != nil {
		return err
	}
	defer ready.Close()
	<-stop
	f.drain()
	return nil
}

type forwarder struct {
	lns  []*net.TCPListener
	work sync.WaitGroup // 监听的端口，以及应用写出的数据还没送完的连接
}

func listen(cfg nodeapi.Forward) (*forwarder, error) {
	f := &forwarder{}
	for _, o := range cfg.Out {
		// 有的程序把 localhost 解析成 ::1 之后不会再试 127.0.0.1，所以两个都监听
		for _, host := range []string{"127.0.0.1", "::1"} {
			l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(o.Port)))
			if host == "::1" && (errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EAFNOSUPPORT)) {
				continue // 没有 IPv6
			}
			if err != nil {
				return nil, err
			}
			f.accept(l, func(app *net.TCPConn) {
				if peer := dial(o.To); peer != nil {
					f.join(app, peer)
				} else {
					f.refuse(app)
				}
			})
		}
	}
	for _, i := range cfg.In {
		l, err := net.Listen("tcp", fmt.Sprintf(":%d", i.Port))
		if err != nil {
			return nil, err
		}
		port := strconv.Itoa(i.To)
		f.accept(l, func(peer *net.TCPConn) {
			// 应用通常监听 127.0.0.1 或全部地址，也可能只监听 ::1 或 Pod 自己的地址
			self := peer.LocalAddr().(*net.TCPAddr).IP.String()
			if app := dial("127.0.0.1:"+port, "[::1]:"+port, net.JoinHostPort(self, port)); app != nil {
				f.join(app, peer)
			} else {
				f.refuse(peer)
			}
		})
	}
	return f, nil
}

func (f *forwarder) accept(l net.Listener, handle func(*net.TCPConn)) {
	f.lns = append(f.lns, l.(*net.TCPListener))
	f.work.Add(1)
	go func() {
		defer f.work.Done()
		for {
			c, err := l.Accept()
			switch {
			case err == nil:
				f.work.Add(1) // handle 负责 Done
				go handle(c.(*net.TCPConn))
			case errors.Is(err, os.ErrDeadlineExceeded): // 见 drain
				l.Close()
				return
			default: // 例如打开的文件太多，等一会儿再试
				fmt.Fprintln(os.Stderr, err)
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
}

// drain 在应用退出之后调用。应用已经建立的连接、已经写出的数据都要送到，和它直接连接对方时一样。
func (f *forwarder) drain() {
	for _, l := range f.lns { // 不直接关闭：那样会丢掉已经连上、还没来得及接受的连接
		l.SetDeadline(time.Now().Add(20 * time.Millisecond))
	}
	done := make(chan struct{})
	go func() { f.work.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(flushTimeout):
	}
}

// refuse 用在对方连不上时。连接已经接受，没法再"拒绝"了，
// 所以重置它，让发起的一方看到错误，而不是一次正常的空连接。
func (f *forwarder) refuse(c *net.TCPConn) {
	reset(c)
	f.work.Done()
}

// join 把两个连接接在一起。app 是通往本 Pod 应用的一端。
func (f *forwarder) join(app, peer *net.TCPConn) {
	back := make(chan struct{})
	go func() { pipe(app, peer); close(back) }()
	pipe(peer, app)
	flush(peer)
	f.work.Done() // 应用退出后，不必再等对方关闭它那一侧
	<-back
	app.Close()
	peer.Close()
}

// pipe 把 src 的数据送到 dst。正常结束时只关闭这一个方向，异常断开时把异常也传过去。
func pipe(dst, src *net.TCPConn) {
	if _, err := io.Copy(dst, src); err != nil {
		flush(dst) // 断开之前收到的数据仍然有效
		reset(dst)
		reset(src)
		return
	}
	dst.CloseWrite()
}

func dial(addrs ...string) *net.TCPConn {
	for _, a := range addrs {
		if c, err := net.DialTimeout("tcp", a, dialTimeout); err == nil {
			return c.(*net.TCPConn)
		}
	}
	return nil
}

// reset 用 RST 而不是正常的结束来关闭连接。
func reset(c *net.TCPConn) {
	c.SetLinger(0)
	c.Close()
}

// flush 等对方的内核确认收到全部数据。Pod 删除时网络空间也会消失，那时还没送出的数据就丢了。
func flush(c *net.TCPConn) {
	raw, err := c.SyscallConn()
	if err != nil {
		return
	}
	for end := time.Now().Add(flushTimeout); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		done := true
		err := raw.Control(func(fd uintptr) {
			i, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
			done = err != nil || i.State == unix.BPF_TCP_CLOSE || i.Unacked == 0 && i.Notsent_bytes == 0
		})
		if err != nil || done { // err 表示连接已经关闭
			return
		}
	}
}
