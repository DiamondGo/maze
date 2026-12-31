// maze-node 在 k3s 的 Pod 里运行，由 maze 部署。它没有特权，也不带其他依赖。
//
//	maze-node forward <JSON>             和应用一起运行：把声明过的连接转到 127.0.0.1
//	maze-node wait <socket> [forward]    应用启动前运行：确认网络隔离已经生效，转发器已经就绪
//	maze-node canary <目录>              在驱动的 Pod 里运行：供 wait 试探，并把自己放进目录供应用的 Pod 使用
package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"maze/internal/nodeapi"
)

func main() {
	err := errors.New("用法：maze-node forward <JSON> | wait <socket> [forward] | canary <目录>")
	if args := os.Args[1:]; len(args) > 1 {
		switch args[0] {
		case "forward":
			err = forward(args[1])
		case "wait":
			if err = isolated(args[1], nodeapi.IsolationTimeout); err == nil && len(args) > 2 {
				err = forwarding()
			}
		case "canary":
			err = canary(args[1], os.Getenv("POD_IP"))
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// canary 监听一个谁都能连的 TCP 端口，并在 dir 的 socket 上告诉别人这个端口的地址。
// socket 不经过网络，所以网络隔离之后仍然能用它确认金丝雀还活着。
func canary(dir, ip string) error {
	exe, err := os.Open("/proc/self/exe")
	if err != nil {
		return err
	}
	defer exe.Close()
	tmp := filepath.Join(dir, "."+nodeapi.NodeProgram)
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, exe)
	if err := errors.Join(err, f.Close(), os.Chmod(tmp, 0o555), os.Rename(tmp, filepath.Join(dir, nodeapi.NodeProgram))); err != nil {
		return err
	}

	tcp, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return err
	}
	sock := filepath.Join(dir, nodeapi.CanarySocket)
	os.Remove(sock)
	unix, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	if err := os.Chmod(sock, 0o666); err != nil {
		return err
	}
	// 重启过的金丝雀，编号不同
	id := fmt.Sprintf("%s %d\n", tcp.Addr(), time.Now().UnixNano())
	failed := make(chan error, 2)
	serve := func(l net.Listener, reply string) {
		for {
			c, err := l.Accept()
			if err != nil {
				failed <- err
				return
			}
			c.SetDeadline(time.Now().Add(time.Second))
			io.WriteString(c, reply)
			c.Close()
		}
	}
	go serve(tcp, "")
	go serve(unix, id)
	return <-failed
}

func askCanary(sock string) (id, addr string, err error) {
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return "", "", err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Second))
	b, err := io.ReadAll(c)
	if err != nil {
		return "", "", err
	}
	if _, err := fmt.Sscan(string(b), &addr); err != nil {
		return "", "", err
	}
	return string(b), addr, nil
}

// isolated 反复连接金丝雀的端口，直到连不上为止。
//
// k8s 不保证 Pod 启动时网络策略已经生效（实测 k3s 有约 0.2 秒的空窗，期间什么都能访问）。
// 金丝雀允许任何人连接，所以连不上就说明本 Pod 的策略已经生效，前提是它一直活着：
// 连接前后都通过 socket 问一次，答案相同才算数。集群不执行网络策略时会一直连得上，于是超时退出，应用不会启动。
func isolated(sock string, limit time.Duration) error {
	why := errors.New("网络隔离没有生效，拒绝启动应用。请检查集群是否支持 NetworkPolicy")
	last := why
	deadline := time.Now().Add(limit)
	for blocked := 0; blocked < 2; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			return last
		}
		before, addr, err := askCanary(sock)
		if err != nil {
			blocked, last = 0, fmt.Errorf("无法确认网络隔离是否生效，拒绝启动应用：%w", err)
			continue
		}
		c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			c.Close()
			blocked, last = 0, why
			continue
		}
		if after, _, err := askCanary(sock); err != nil || after != before {
			blocked, last = 0, fmt.Errorf("无法确认网络隔离是否生效，拒绝启动应用：金丝雀中途重启了")
			continue
		}
		blocked++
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
