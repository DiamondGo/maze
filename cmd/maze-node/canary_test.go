package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"maze/internal/nodeapi"
)

// answer 在 sock 上依次用 replies 回答，最后一个一直重复。
func answer(t *testing.T, sock string, replies ...string) {
	l, err := net.Listen("unix", sock)
	must(t, err)
	t.Cleanup(func() { l.Close() })
	go func() {
		for i := 0; ; i++ {
			c, err := l.Accept()
			if err != nil {
				return
			}
			io.WriteString(c, replies[min(i, len(replies)-1)])
			c.Close()
		}
	}()
}

func TestIsolated(t *testing.T) {
	closed := fmt.Sprintf("127.0.0.1:%d", free(t)) // 连不上的地址，相当于被隔离
	const short = 400 * time.Millisecond
	sock := func() string { return filepath.Join(t.TempDir(), "s") }

	s := sock()
	answer(t, s, closed+" 1\n")
	if err := isolated(s, short); err != nil {
		t.Errorf("已隔离：%v", err)
	}
	// 金丝雀不在：连不上什么都不能说明
	if err := isolated(sock(), short); err == nil || !strings.Contains(err.Error(), "无法确认") {
		t.Errorf("金丝雀不在时应当拒绝：%v", err)
	}
	// 连接前后不是同一个金丝雀
	var many []string
	for i := range 1000 {
		many = append(many, fmt.Sprintf("%s %d\n", closed, i))
	}
	s = sock()
	answer(t, s, many...)
	if err := isolated(s, short); err == nil || !strings.Contains(err.Error(), "重启") {
		t.Errorf("金丝雀不停重启时应当拒绝：%v", err)
	}
}

func TestCanary(t *testing.T) {
	dir := t.TempDir()
	go canary(dir, "127.0.0.1")
	sock := filepath.Join(dir, nodeapi.CanarySocket)
	for range 100 {
		if _, _, err := askCanary(sock); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 能连上就是没有隔离
	if err := isolated(sock, 400*time.Millisecond); err == nil || !strings.Contains(err.Error(), "没有生效") {
		t.Errorf("没有隔离时应当拒绝：%v", err)
	}
	if st, err := os.Stat(filepath.Join(dir, nodeapi.NodeProgram)); err != nil || st.Mode() != 0o555 {
		t.Errorf("没有放好程序：%v", err)
	}
}
