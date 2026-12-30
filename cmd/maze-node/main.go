// maze-node 在 k3s 的 Pod 里运行，由 maze 启动。它单独编译，不带其他依赖，因为 helper 需要特权。
//
//	maze-node helper <JSON>            挂载 overlay 并监听一个端口，收到 SIGTERM 时卸载。只有它有特权
//	maze-node forward <JSON>           和应用一起运行：把声明过的连接转到 127.0.0.1
//	maze-node wait <地址> [forward]    应用启动前运行：确认网络隔离已经生效，转发器已经就绪
//
// 等 CSI 驱动做好之后，helper 会被它取代。
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"maze/internal/nodeapi"

	"golang.org/x/sys/unix"
)

func main() {
	err := errors.New("用法：maze-node helper <JSON> | forward <JSON> | wait <地址> [forward]")
	if args := os.Args[1:]; len(args) > 1 {
		switch args[0] {
		case "helper":
			err = helper(args[1])
		case "forward":
			err = forward(args[1])
		case "wait":
			if err = isolated(args[1]); err == nil && len(args) > 2 {
				err = forwarding()
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errMounted) {
			os.Exit(nodeapi.ExitStillMounted)
		}
		os.Exit(1)
	}
}

var errMounted = errors.New("overlay 没有卸载")

func helper(arg string) error {
	var h nodeapi.Helper
	if err := json.Unmarshal([]byte(arg), &h); err != nil {
		return err
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	for i, m := range h.Mounts {
		if err := mount(m); err != nil {
			return errors.Join(err, unmountAll(h.Mounts[:i]))
		}
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", h.Port))
	if err != nil {
		return errors.Join(err, unmountAll(h.Mounts))
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	fmt.Println(nodeapi.Ready)
	<-stop
	return unmountAll(h.Mounts)
}

func mount(m nodeapi.Overlay) error {
	// 节点断电或 helper 被强杀时会留下旧的挂载。同一个改动层不能同时挂两次
	for {
		if err := unix.Unmount(m.At, unix.UMOUNT_NOFOLLOW); errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
			break
		} else if err != nil {
			return fmt.Errorf("清理 %s 上的旧挂载：%w", m.At, err)
		}
	}
	if err := os.MkdirAll(m.At, 0o755); err != nil {
		return err
	}
	opt := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,userxattr,redirect_dir=nofollow", m.Lower, m.Upper, m.Work)
	if err := unix.Mount("overlay", m.At, "overlay", 0, opt); err != nil {
		return fmt.Errorf("挂载 overlay（%s）：%w", opt, err)
	}
	return nil
}

func unmountAll(ms []nodeapi.Overlay) (err error) {
	for _, m := range ms {
		var e error
		for range 50 { // 应用的 Pod 刚删除时可能还占用着
			if e = unix.Unmount(m.At, unix.UMOUNT_NOFOLLOW); !errors.Is(e, unix.EBUSY) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if e != nil {
			e = fmt.Errorf("%w：%s：%w", errMounted, m.At, e)
		}
		err = errors.Join(err, e)
	}
	return err
}

// isolated 反复连接 helper 的端口，直到连不上为止。
//
// k8s 不保证 Pod 启动时网络策略已经生效（实测 k3s 有约 0.2 秒的空窗，期间什么都能访问）。
// helper 允许任何人连接，所以连不上就说明本 Pod 的策略已经生效。集群不执行网络策略时会一直连得上，
// 于是超时退出，应用不会启动。
func isolated(addr string) error {
	deadline := time.Now().Add(nodeapi.IsolationTimeout)
	for blocked := 0; blocked < 2; time.Sleep(50 * time.Millisecond) {
		if c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err != nil {
			blocked++
			continue
		} else {
			c.Close()
			blocked = 0
		}
		if time.Now().After(deadline) {
			return errors.New("网络隔离没有生效，拒绝启动应用。请检查集群是否支持 NetworkPolicy")
		}
	}
	return nil
}

// forwarding 等转发器打开全部端口，这样应用一启动就能用。
func forwarding() error {
	var err error
	for end := time.Now().Add(nodeapi.IsolationTimeout); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		var c net.Conn
		if c, err = net.Dial("unix", nodeapi.ForwardReady); err == nil {
			return c.Close()
		}
	}
	return fmt.Errorf("转发器没有启动：%w", err)
}
