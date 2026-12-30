package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"

	"golang.org/x/term"
)

// attach 连接应用的输入，out 不为空时也连接输出。
func (k *K3s) attach(ctx context.Context, pod string, in io.Reader, out io.Writer, tty bool, size remotecommand.TerminalSizeQueue) error {
	url := k.c.CoreV1().RESTClient().Post().Resource("pods").Namespace(k.ns).Name(pod).SubResource("attach").
		VersionedParams(&core.PodAttachOptions{Container: "app", Stdin: true, Stdout: out != nil, TTY: tty}, scheme.ParameterCodec).URL()
	ws, err := remotecommand.NewWebSocketExecutor(k.cfg, "GET", url.String())
	if err != nil {
		return err
	}
	spdy, err := remotecommand.NewSPDYExecutor(k.cfg, "POST", url)
	if err != nil {
		return err
	}
	x, err := remotecommand.NewFallbackExecutor(ws, spdy, httpstream.IsUpgradeFailure)
	if err != nil {
		return err
	}
	return x.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: in, Stdout: out, Tty: tty, TerminalSizeQueue: size})
}

// terminal 把当前终端交给应用。
func (k *K3s) terminal(ctx context.Context, pod string) error {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, old)
	// 连上之前应用已经输出的内容只在日志里，而日志只有完整的行。
	// 所以一开始就输出、又不换行的提示会看不到。shell 不受影响：窗口大小变化时它会重画提示符
	if b, err := k.c.CoreV1().Pods(k.ns).GetLogs(pod, &core.PodLogOptions{Container: "app"}).DoRaw(ctx); err == nil {
		os.Stdout.Write(b)
	}
	q := make(winch, 1)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGWINCH)
	defer signal.Stop(sig)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		defer close(q)
		for {
			if w, h, err := term.GetSize(fd); err == nil {
				select {
				case q <- remotecommand.TerminalSize{Width: uint16(w), Height: uint16(h)}:
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-sig:
			case <-ctx.Done():
				return
			}
		}
	}()
	if err := k.attach(ctx, pod, os.Stdin, os.Stdout, true, q); err != nil && ctx.Err() == nil {
		// 应用在连上之前就退出了，上面已经输出过它的日志
		if k.alive(ctx, pod) {
			return fmt.Errorf("连接应用的终端：%w", err)
		}
	}
	return nil
}

type winch chan remotecommand.TerminalSize

func (w winch) Next() *remotecommand.TerminalSize {
	s, ok := <-w
	if !ok {
		return nil
	}
	return &s
}
