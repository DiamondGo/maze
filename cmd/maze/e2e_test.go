package main

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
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
	build := exec.Command("go", "build", "-buildvcs=false", "-o", dir, ".", "../maze-csi", "../maze-node")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		panic(string(out))
	}
	if _, err := os.Stat("/tmp/maze-far"); err == nil && os.Getenv("MAZE_TEST_FAR") == "" {
		os.Setenv("MAZE_TEST_FAR", "/tmp/maze-far") // make k3s-up 只把这个目录交给了 k3s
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
	root, kind string
	leave      func() // 停用 k3s，删掉命名空间
}

// kubeconfig 是 make k3s-up 写的。没有时跳过 k3s 的测试。
func kubeconfig(t *testing.T) string {
	p := os.Getenv("MAZE_TEST_KUBECONFIG")
	if p == "" {
		p, _ = filepath.Abs("../../.k3s/kubeconfig.yaml")
	}
	if _, err := os.Stat(p); err != nil {
		t.Skip("需要 k3s，先运行 make k3s-up")
	}
	return p
}

// both 让同一个测试在两种运行方式上各跑一遍。
func both(t *testing.T, fn func(c cli)) {
	t.Parallel()
	for _, kind := range []string{"docker", "k3s"} {
		t.Run(kind, func(t *testing.T) { t.Parallel(); fn(setup(t, kind)) })
	}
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

// start 在后台运行应用，等它输出 up 之后返回。
func (c cli) start(app, script string) *exec.Cmd {
	c.Helper()
	cmd := exec.Command(bin, "run", app, "--", "sh", "-c", script)
	cmd.Env = append(os.Environ(), "MAZE_ROOT="+c.root)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	tu.Must(c, err)
	tu.Must(c, cmd.Start())
	c.Cleanup(func() { c.try("stop", app); cmd.Wait() })
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if sc.Text() == "up" {
			go io.Copy(io.Discard, out)
			return cmd
		}
	}
	c.Fatalf("%s 没有启动", app)
	return nil
}

func setup(t *testing.T, kind string) cli {
	if testing.Short() {
		t.Skip("需要 docker")
	}
	c := cli{t, tu.Dir(t), kind, func() {}}
	if kind == "k3s" {
		kubeconfig(t)
	}
	tu.Write(t, c.root+"/Documents/Tax/a.txt", "a1\n")
	tu.Write(t, c.root+"/Documents/Tax/b.txt", "b1\n")
	tu.Write(t, c.root+"/Documents/private.txt", "私密")
	tu.Write(t, c.root+"/dotfiles/git/config", "[user]")
	tu.Write(t, c.root+"/dotfiles/ssh/key", "私钥")
	tu.Write(t, c.root+"/.config/others/token", "别人的")
	tu.Write(t, c.root+"/objs.yaml", yaml)
	c.ok("init", c.root)
	if kind == "k3s" {
		c.ok("runtime", "k3s", kubeconfig(t))
		c.leave = sync.OnceFunc(func() {
			if out, err := c.try("runtime", "docker"); err != nil {
				t.Errorf("清理集群：%s", out)
			}
		})
		t.Cleanup(c.leave)
	}
	c.ok("apply", "-f", c.root+"/objs.yaml")
	return c
}

// 应用只能看到声明过的内容，权限最小，自己的配置互不可见。
func TestIsolation(t *testing.T) { both(t, isolation) }

func isolation(c cli) {
	t := c.T
	out := c.sh("one", `mkdir -p ~/.config/one && echo secret1 > ~/.config/one/c && find ~ | sort
		echo "uid=$(id -u) caps=$(grep CapEff /proc/self/status | cut -f2) nnp=$(grep NoNewPrivs /proc/self/status | cut -f2)"
		grep Documents/Tax /proc/self/mountinfo; ls /var/run/secrets 2>&1
		touch /etc/x ~/.config/git/x 2>&1; ls /sys/class/net; ls /var/run/docker.sock 2>&1; true`)
	for _, w := range []string{"/home/u/Documents/Tax/a.txt", "/home/u/.config/git/config", "caps=0000000000000000", "nnp=1",
		"/etc/x: Read-only file system", ".config/git/x: Read-only file system"} {
		if !strings.Contains(out, w) {
			t.Errorf("缺少 %q", w)
		}
	}
	hidden := []string{"private.txt", "ssh", "others", "uid=0", c.root}
	if c.kind == "docker" {
		hidden = append(hidden[:4], "eth0") // docker 的挂载表里有宿主机路径
	}
	for _, w := range hidden {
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
func TestTwoAppsAndOwner(t *testing.T) { both(t, twoAppsAndOwner) }

func twoAppsAndOwner(c cli) {
	t := c.T
	done := make(chan string, 2)
	for _, app := range []string{"one", "two"} {
		go func() {
			out, _ := c.try("run", app, "--", "sh", "-c", "cd ~/Documents/Tax; echo "+app+" > a.txt; echo x > "+app+".txt; mv b.txt b-"+app+".txt; sleep 4")
			done <- out
		}()
	}
	for i := 0; ; i++ { // 等两个应用都改完，这时它们都还在运行
		_, e1 := os.Stat(c.root + "/.maze/apps/one/layers/docs/upper/b-one.txt")
		_, e2 := os.Stat(c.root + "/.maze/apps/two/layers/docs/upper/b-two.txt")
		if e1 == nil && e2 == nil {
			break
		}
		if i > 300 {
			t.Fatal("应用没有启动")
		}
		time.Sleep(100 * time.Millisecond)
	}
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
func TestUninstall(t *testing.T) { both(t, uninstall) }

func uninstall(c cli) {
	t := c.T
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
func TestPlantedSymlink(t *testing.T) { both(t, plantedSymlink) }

func plantedSymlink(c cli) {
	t := c.T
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

// 目录在另一个分区时，从运行到归档全程都在那个分区。
func TestOtherPartition(t *testing.T) { both(t, otherPartition) }

func otherPartition(c cli) {
	t := c.T
	far := tu.Far(t)
	t.Cleanup(c.leave) // 要在 far 删除之前
	tu.Write(t, far+"/Videos/a", "1")
	yaml := `
kind: HomeDir
metadata: {name: videos}
spec: {path: ` + far + `/Videos, accept: [{from: "*", merge: auto}]}
---
kind: App
metadata: {name: v}
spec: {image: "alpine:latest", mounts: [{dir: videos, mode: propose, at: Videos}, {dir: docs, mode: cow}]}
`
	tu.Write(t, c.root+"/v.yaml", yaml)
	if out, err := c.try("apply", "-f", c.root+"/v.yaml"); err == nil {
		t.Errorf("没登记的分区应该拒绝：%s", out)
	}
	c.ok("storage", "add", "far", far)
	c.ok("apply", "-f", c.root+"/v.yaml")
	c.sh("v", "echo 2 > ~/Videos/a; echo cow > ~/Documents/Tax/a.txt")
	for _, p := range []string{far + "/.maze/apps/v/layers/videos/upper/a", c.root + "/.maze/apps/v/layers/docs/upper/a.txt"} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("改动不在它的分区：%v", err)
		}
	}
	c.ok("submit", "v")
	if b, _ := os.ReadFile(far + "/Videos/a"); string(b) != "2\n" {
		t.Errorf("没有合并：%q", b)
	}
	c.sh("v", "echo 3 > ~/Videos/a")
	if out := c.ok("rm", "v", "--archive"); !strings.Contains(out, far+"/.maze/attic/v/") {
		t.Errorf("应说明归档在哪里：%s", out)
	}
	c.ok("attic", "restore", "v")
	c.ok("apply", "-f", c.root+"/v.yaml")
	if out := c.sh("v", "cat ~/Videos/a ~/Documents/Tax/a.txt"); !strings.HasPrefix(out, "3\ncow\n") {
		t.Errorf("恢复后不对：%s", out)
	}
	c.file("Documents/Tax/a.txt", "a1\n")
}

func TestExitCodeAndRealHome(t *testing.T) { both(t, exitCodeAndRealHome) }

func exitCodeAndRealHome(c cli) {
	t := c.T
	_, err := c.try("run", "one", "--", "sh", "-c", "exit 7")
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 7 {
		t.Errorf("退出码：%v", err)
	}
	home, _ := os.UserHomeDir()
	if out, err := c.try("init", home); err == nil {
		t.Errorf("原型不应接受真实用户目录：%s", out)
	}
}

// maze 被强杀后应用可能还在运行：这时不能碰它的改动，停止之后一切正常。
func TestKilledMaze(t *testing.T) { both(t, killedMaze) }

func killedMaze(c cli) {
	cmd := c.start("one", "echo 2 > ~/Documents/Tax/a.txt; echo up; sleep 1000")
	tu.Must(c, cmd.Process.Kill())
	cmd.Wait()
	for _, a := range [][]string{{"submit", "one"}, {"rm", "one", "--discard"}, {"run", "one", "--", "true"}} {
		if out, err := c.try(a...); err == nil || !strings.Contains(out, "还在运行") {
			c.Errorf("应用还在运行时应该拒绝 %v：%s", a, out)
		}
	}
	c.file("Documents/Tax/a.txt", "a1\n")
	c.ok("stop", "one")
	c.ok("stop", "one") // 没在运行也不报错
	c.ok("submit", "one")
	c.file("Documents/Tax/a.txt", "2\n")
}

// Ctrl-C 之后要清理干净，应用不能留在后台。
func TestInterrupt(t *testing.T) { both(t, interrupt) }

func interrupt(c cli) {
	cmd := c.start("one", "echo up; sleep 1000")
	tu.Must(c, cmd.Process.Signal(syscall.SIGTERM))
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		c.Fatal("没有退出")
	}
	c.sh("one", "true") // 若有残留会报"还在运行"
}

// 终端模式：有真正的终端，能交互。
func TestTerminal(t *testing.T) { both(t, terminal) }

func terminal(c cli) {
	if _, err := exec.LookPath("script"); err != nil {
		c.Skip("需要 script 命令")
	}
	cmd := exec.Command("script", "-qec", bin+" run one -- sh -c 'test -t 0 && test -t 1 && echo is-tty; sleep 1; printf name:; read x; echo got-$x; exit 5'", "/dev/null")
	cmd.Env = append(os.Environ(), "MAZE_ROOT="+c.root)
	in, err := cmd.StdinPipe()
	tu.Must(c, err)
	out, err := cmd.StdoutPipe()
	tu.Must(c, err)
	tu.Must(c, cmd.Start())
	var b bytes.Buffer
	buf := make([]byte, 4096)
	for sent := false; ; {
		n, err := out.Read(buf)
		b.Write(buf[:n])
		if !sent && strings.Contains(b.String(), "name:") {
			sent = true
			io.WriteString(in, "bob\n")
		}
		if err != nil {
			break
		}
	}
	err = cmd.Wait()
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 5 || !strings.Contains(b.String(), "is-tty") || !strings.Contains(b.String(), "got-bob") {
		c.Errorf("%v\n%s", err, b.String())
	}
}
