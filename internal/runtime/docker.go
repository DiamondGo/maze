package runtime

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"maze/internal/spec"
	"maze/internal/store"
)

// Docker 用本机的 Docker 运行应用。应用没有任何网络。
type Docker struct{ s *store.Store }

// scope 区分不同的 maze 目录，它们可以有同名应用。
func scope(s *store.Store) string {
	h := sha256.Sum256([]byte(s.Root))
	return fmt.Sprintf("maze-%x", h[:4])
}

func (d *Docker) name(app string) string { return scope(d.s) + "-" + app }

func (d *Docker) Check(a *spec.App) (notes []string, err error) {
	if a.Internet == "any" || len(a.Listen) > 0 || len(a.Connect) > 0 {
		notes = append(notes, "internet / listen / connect 要用 k3s 运行才生效，现在应用没有任何网络")
	}
	return notes, nil
}

func (d *Docker) Sync() error  { return nil }
func (d *Docker) Leave() error { return nil }

func (d *Docker) Running(app string) (bool, error) {
	out, err := exec.Command("docker", "ps", "-aq", "--filter", "name=^/?"+d.name(app)+"$").Output()
	if err != nil {
		return false, fmt.Errorf("查询 docker 失败：%w", err)
	}
	return len(strings.TrimSpace(string(out))) > 0, nil
}

func (d *Docker) Stop(app string) error {
	on, err := d.Running(app)
	if err != nil || !on {
		return err
	}
	if out, err := exec.Command("docker", "stop", d.name(app)).CombinedOutput(); err != nil {
		return fmt.Errorf("停止 %s：%s", app, strings.TrimSpace(string(out)))
	}
	for range 100 { // 退出后由 --rm 在后台删除；从没启动成功的容器不会自动删除，所以再补一次
		exec.Command("docker", "rm", "-f", d.name(app)).Run()
		if on, err = d.Running(app); err != nil || !on {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("%s 的容器没有删除干净", app)
}

func (d *Docker) Start(app string, mounts []Mount, argv []string, tty bool) (func() (int, error), error) {
	a, err := d.s.App(app)
	if err != nil {
		return nil, err
	}
	mem, cpus, pids := limits(a)
	if a.Limits.Pids > 0 {
		pids = a.Limits.Pids
	}
	cmd := []string{"run", "--rm", "--init", "-i", "--name", d.name(app), "--label", "maze.app=" + app,
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--network", "none",
		"--memory", fmt.Sprint(mem), "--cpus", fmt.Sprint(cpus), "--pids-limit", fmt.Sprint(pids),
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=512m,mode=1777", "--workdir", Home, "--env", "HOME=" + Home}
	if tty {
		cmd = append(cmd, "-t")
	}
	for _, k := range slices.Sorted(maps.Keys(a.Env)) {
		cmd = append(cmd, "--env", k+"="+a.Env[k])
	}
	for _, m := range mounts {
		arg, err := dockerMount(m)
		if err != nil {
			return nil, err
		}
		cmd = append(cmd, "--mount", arg)
	}
	if len(argv) == 0 {
		argv = a.Command
	}
	cmd = append(append(cmd, a.Image), argv...)
	return func() (int, error) { return runDocker(cmd) }, nil
}

func dockerMount(m Mount) (string, error) {
	paths := []string{m.At, m.Src}
	if m.Layer != nil {
		paths = append(paths, m.Layer.Base)
	}
	for _, p := range paths {
		if _, err := store.MountSafe(p); err != nil {
			return "", err
		}
	}
	dst := filepath.Join(Home, m.At)
	if m.Layer != nil {
		return fmt.Sprintf(`type=volume,dst=%s,volume-nocopy=true,volume-driver=local,`+
			`volume-opt=type=overlay,volume-opt=device=overlay,"volume-opt=o=lowerdir=%s,upperdir=%s,workdir=%s,userxattr,redirect_dir=nofollow"`,
			dst, m.Src, m.Layer.Upper(), m.Layer.Work()), nil
	}
	arg := "type=bind,src=" + m.Src + ",dst=" + dst
	if m.ReadOnly {
		arg += ",readonly"
	}
	return arg, nil
}

// limits 返回应用的内存、CPU 和进程数上限，没写的用默认值。
func limits(a *spec.App) (mem int64, cpus float64, pids int) {
	mem, cpus, pids = 2<<30, 2, 512
	if n, _ := spec.Bytes(a.Limits.Memory); n > 0 { // 格式在 apply 时已检查
		mem = n
	}
	if a.Limits.CPUs > 0 {
		cpus = a.Limits.CPUs
	}
	return
}

func runDocker(args []string) (int, error) {
	c := exec.Command("docker", args...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	sig := make(chan os.Signal, 4)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	if err := c.Start(); err != nil {
		return 0, err
	}
	go func() {
		for x := range sig {
			if x != syscall.SIGINT { // 终端已经把 Ctrl-C 直接发给 docker 了
				c.Process.Signal(x)
			}
		}
	}()
	err := c.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return 0, err
}
