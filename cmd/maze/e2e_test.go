package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tu "maze/internal/testutil"
)

var bin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "maze-bin-")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "maze")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

const yaml = `
kind: HomeDir
metadata: {name: docs}
spec: {path: Documents/Tax, accept: [{from: "*", merge: auto}]}
---
kind: HomeDir
metadata: {name: dotfiles}
spec: {path: dotfiles}
---
kind: App
metadata: {name: one}
spec:
  image: alpine:latest
  mounts:
    - {dir: docs, mode: propose}
    - {dir: dotfiles, subPath: git, at: .config/git, mode: ro}
---
kind: App
metadata: {name: two}
spec: {image: "alpine:latest", mounts: [{dir: docs, mode: propose}]}
`

type cli struct {
	*testing.T
	root string
}

func (c cli) try(args ...string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "MAZE_ROOT="+c.root)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	return b.String(), err
}

func (c cli) ok(args ...string) string {
	c.Helper()
	out, err := c.try(args...)
	if err != nil {
		c.Fatalf("maze %v：%v\n%s", args, err, out)
	}
	return out
}

func (c cli) sh(app, script string) string {
	c.Helper()
	return c.ok("run", app, "--", "sh", "-c", script)
}

func (c cli) file(path, want string) {
	c.Helper()
	b, _ := os.ReadFile(filepath.Join(c.root, path))
	if string(b) != want {
		c.Errorf("%s 是 %q，应为 %q", path, b, want)
	}
}

func setup(t *testing.T) cli {
	if testing.Short() {
		t.Skip("需要 docker")
	}
	c := cli{t, tu.Dir(t)}
	tu.Write(t, c.root+"/Documents/Tax/a.txt", "a1\n")
	tu.Write(t, c.root+"/Documents/Tax/b.txt", "b1\n")
	tu.Write(t, c.root+"/Documents/private.txt", "私密")
	tu.Write(t, c.root+"/dotfiles/git/config", "[user]")
	tu.Write(t, c.root+"/dotfiles/ssh/key", "私钥")
	tu.Write(t, c.root+"/.config/others/token", "别人的")
	tu.Write(t, c.root+"/objs.yaml", yaml)
	c.ok("init", c.root)
	c.ok("apply", "-f", c.root+"/objs.yaml")
	return c
}

// 应用只能看到声明过的内容，权限最小，自己的配置互不可见。
func TestIsolation(t *testing.T) {
	t.Parallel()
	c := setup(t)
	out := c.sh("one", `mkdir -p ~/.config/one && echo secret1 > ~/.config/one/c && find ~ | sort
		echo "uid=$(id -u) caps=$(grep CapEff /proc/self/status | cut -f2) nnp=$(grep NoNewPrivs /proc/self/status | cut -f2)"
		touch /etc/x ~/.config/git/x 2>&1; ls /sys/class/net; ls /var/run/docker.sock 2>&1; true`)
	for _, w := range []string{"/home/u/Documents/Tax/a.txt", "/home/u/.config/git/config", "caps=0000000000000000", "nnp=1",
		"/etc/x: Read-only file system", ".config/git/x: Read-only file system"} {
		if !strings.Contains(out, w) {
			t.Errorf("缺少 %q", w)
		}
	}
	for _, w := range []string{"private.txt", "ssh", "others", "uid=0", "eth0"} {
		if strings.Contains(out, w) {
			t.Errorf("不应出现 %q", w)
		}
	}
	if t.Failed() {
		t.Log(out)
	}
	if out := c.sh("two", "find ~"); strings.Contains(out, "one") || strings.Contains(out, "git") {
		t.Errorf("two 看到了 one 的内容：%s", out)
	}
	if out := c.sh("one", "cat ~/.config/one/c"); !strings.Contains(out, "secret1") {
		t.Errorf("one 的配置没有保留：%s", out)
	}
	c.file(".config/others/token", "别人的")
}

// 主人和两个应用同时改同一个目录：不丢任何一方的改动，冲突标出来，能撤销。
func TestTwoAppsAndOwner(t *testing.T) {
	t.Parallel()
	c := setup(t)
	done := make(chan string, 2)
	for _, app := range []string{"one", "two"} {
		go func() {
			out, _ := c.try("run", app, "--", "sh", "-c", "cd ~/Documents/Tax; echo "+app+" > a.txt; echo x > "+app+".txt; mv b.txt b-"+app+".txt; sleep 2")
			done <- out
		}()
	}
	time.Sleep(1200 * time.Millisecond)
	if out, err := c.try("submit", "one"); err == nil {
		t.Errorf("运行中不能提交：%s", out)
	}
	tu.Write(t, c.root+"/Documents/Tax/owner.txt", "主人")
	<-done
	<-done
	c.file("Documents/Tax/a.txt", "a1\n")
	if out := c.ok("diff", "one"); !strings.Contains(out, "-a1") || !strings.Contains(out, "+one") {
		t.Errorf("diff 不对：%s", out)
	}
	c.ok("submit", "one")
	c.file("Documents/Tax/a.txt", "one\n")
	c.file("Documents/Tax/b-one.txt", "b1\n")
	c.file("Documents/Tax/owner.txt", "主人")
	out, err := c.try("submit", "two")
	if err == nil || !strings.Contains(out, "a.txt：双方都修改了它") {
		t.Fatalf("应该报冲突：%s", out)
	}
	c.file("Documents/Tax/a.txt", "one\n")
	if _, err := os.Stat(c.root + "/Documents/Tax/two.txt"); err == nil {
		t.Error("有冲突时不应部分合并")
	}
	id := strings.Fields(c.ok("review"))[0]
	c.ok("review", id)
	out = c.ok("review", id, "--approve", "--take", "both")
	c.file("Documents/Tax/a.txt", "one\n")
	c.file("Documents/Tax/a.two-"+id[len(id)-4:]+".txt", "two\n")
	c.file("Documents/Tax/two.txt", "x\n")
	c.ok("undo", id)
	if _, err := os.Stat(c.root + "/Documents/Tax/two.txt"); err == nil {
		t.Errorf("撤销没有生效：%s", out)
	}
	c.file("Documents/Tax/owner.txt", "主人")
}

// 卸载、归档、恢复、重装。
func TestUninstall(t *testing.T) {
	t.Parallel()
	c := setup(t)
	out := c.sh("one", "mkdir -p ~/.local/share/one ~/.cache/one; echo data > ~/.local/share/one/db; echo c > ~/.cache/one/c; echo doc > ~/Documents/letter.txt; echo new > ~/Documents/Tax/a.txt")
	if !strings.Contains(out, "~/Documents/letter.txt") || strings.Contains(out, "db") {
		t.Errorf("应提示文档存在了私有空间：%s", out)
	}
	c.ok("rm", "one")
	if out := c.ok("state"); !strings.Contains(out, "闲置") {
		t.Error(out)
	}
	c.ok("rm", "one", "--archive")
	if out := c.ok("search", "letter"); !strings.Contains(out, "letter.txt") {
		t.Error(out)
	}
	c.ok("attic", "restore", "one")
	c.ok("apply", "-f", c.root+"/objs.yaml")
	out = c.sh("one", "cat ~/.local/share/one/db ~/Documents/Tax/a.txt; ls -A ~/.cache | wc -l")
	if !strings.HasPrefix(out, "data\nnew\n0\n") { // 缓存在卸载时已删除
		t.Errorf("恢复后不对：%s", out)
	}
}

// 应用把挂载点换成指向外面的链接：maze 不能跟过去，应当拒绝启动。
func TestPlantedSymlink(t *testing.T) {
	t.Parallel()
	c := setup(t)
	c.sh("one", "true")
	state := c.root + "/.maze/apps/one/state"
	tu.Must(t, os.Rename(state+"/.config", state+"/.config-old"))
	tu.Must(t, os.Symlink(c.root+"/dotfiles/ssh", state+"/.config"))
	if out, err := c.try("run", "one", "--", "true"); err == nil || !strings.Contains(out, "拒绝启动") {
		t.Errorf("应该拒绝：%s", out)
	}
	if _, err := os.Stat(c.root + "/dotfiles/ssh/git"); err == nil {
		t.Error("在外面建了目录")
	}
}

func TestExitCodeAndRealHome(t *testing.T) {
	t.Parallel()
	c := setup(t)
	_, err := c.try("run", "one", "--", "sh", "-c", "exit 7")
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 7 {
		t.Errorf("退出码：%v", err)
	}
	home, _ := os.UserHomeDir()
	if out, err := c.try("init", home); err == nil {
		t.Errorf("原型不应接受真实用户目录：%s", out)
	}
}
