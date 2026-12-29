// Package runtime 用 Docker 运行应用。以后换成 k8s 时替换这个包。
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

	"maze/internal/fsx"
	"maze/internal/layer"
	"maze/internal/merge"
	"maze/internal/store"
)

// Home 是容器里的 $HOME。
const Home = "/home/u"

func ContainerName(s *store.Store, app string) string {
	h := sha256.Sum256([]byte(s.Root)) // 不同的根目录可以有同名应用
	return fmt.Sprintf("maze-%x-%s", h[:4], app)
}

// Running 判断应用的容器是否存在。即使 maze 被杀，容器也可能还在。
func Running(s *store.Store, app string) (bool, error) {
	out, err := exec.Command("docker", "ps", "-aq", "--filter", "name=^/?"+ContainerName(s, app)+"$").Output()
	if err != nil {
		return false, fmt.Errorf("查询 docker 失败：%w", err)
	}
	return len(strings.TrimSpace(string(out))) > 0, nil
}

// Prepare 准备卷和改动层，返回 docker 的挂载参数。调用者要持有应用锁。
func Prepare(s *store.Store, app string) (args, notes []string, err error) {
	a, err := s.App(app)
	if err != nil {
		return nil, nil, err
	}
	base := s.AppDir(app)
	state := filepath.Join(base, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		return nil, nil, err
	}
	safe := func(p string) string {
		q, e := store.MountSafe(p)
		err = errors.Join(err, e)
		return q
	}
	bind := func(src, at, opt string) {
		args = append(args, "--mount", "type=bind,src="+safe(src)+",dst="+filepath.Join(Home, safe(at))+opt)
	}
	// 预先建好挂载点。否则 docker 会以 root 身份建，应用就写不了同级目录了
	point := func(at string, dir bool) {
		mk := fsx.MkdirAll
		if !dir {
			mk = fsx.Touch
		}
		if e := mk(state, at); errors.Is(e, fsx.ErrUnsafe) {
			err = errors.Join(err, fmt.Errorf("应用数据里的挂载点 %s 被应用换成了链接或文件，拒绝启动", at))
		} else {
			err = errors.Join(err, e)
		}
	}
	bind(state, "", "")
	for _, c := range append([]string{".cache"}, a.Cache...) {
		d := filepath.Join(base, "cache", strings.NewReplacer("%", "%25", "/", "%2F").Replace(c))
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, nil, err
		}
		point(c, true)
		bind(d, c, "")
	}
	for _, m := range a.Mounts {
		at, e := s.MountAt(m)
		if e != nil {
			return nil, nil, e
		}
		if m.Mode == "ro" || m.Mode == "rw" {
			src, e := layer.Source(s, m.Dir, m.SubPath, false)
			if e != nil {
				return nil, nil, e
			}
			st, e := os.Stat(src)
			if e != nil {
				return nil, nil, e
			}
			point(at, st.IsDir())
			bind(src, at, map[string]string{"ro": ",readonly", "rw": ""}[m.Mode])
			continue
		}
		l := layer.Of(s, app, m.Dir, m.SubPath)
		lower, e := l.Lower(s)
		if e != nil {
			return nil, nil, e
		}
		if r, e := merge.Pending(s, app, l); e != nil {
			return nil, nil, e
		} else if r == nil {
			if e := l.Tidy(lower); e != nil {
				return nil, nil, e
			}
		}
		n, e := l.Prepare(lower)
		if e != nil {
			return nil, nil, e
		}
		if n > layer.Big {
			notes = append(notes, fmt.Sprintf("%s 有 %d 个文件，建议用 subPath 只挂需要的部分", m.Dir, n))
		}
		point(at, true)
		args = append(args, "--mount", fmt.Sprintf(`type=volume,dst=%s,volume-nocopy=true,volume-driver=local,`+
			`volume-opt=type=overlay,volume-opt=device=overlay,"volume-opt=o=lowerdir=%s,upperdir=%s,workdir=%s,userxattr,redirect_dir=nofollow"`,
			filepath.Join(Home, safe(at)), safe(lower), safe(l.Upper()), safe(l.Work())))
	}
	return args, notes, err
}

// Command 返回完整的 docker 参数。
func Command(s *store.Store, app string, mounts, argv []string, tty bool) ([]string, error) {
	a, err := s.App(app)
	if err != nil {
		return nil, err
	}
	mem, cpus, pids := "2g", 2.0, 512
	if a.Limits.Memory != "" {
		mem = a.Limits.Memory
	}
	if a.Limits.CPUs > 0 {
		cpus = a.Limits.CPUs
	}
	if a.Limits.Pids > 0 {
		pids = a.Limits.Pids
	}
	cmd := []string{"run", "--rm", "--init", "-i", "--name", ContainerName(s, app), "--label", "maze.app=" + app,
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--network", "none",
		"--memory", mem, "--cpus", fmt.Sprint(cpus), "--pids-limit", fmt.Sprint(pids),
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=512m,mode=1777", "--workdir", Home, "--env", "HOME=" + Home}
	if tty {
		cmd = append(cmd, "-t")
	}
	for _, k := range slices.Sorted(maps.Keys(a.Env)) {
		cmd = append(cmd, "--env", k+"="+a.Env[k])
	}
	if len(argv) == 0 {
		argv = a.Command
	}
	return append(append(append(cmd, mounts...), a.Image), argv...), nil
}

// Run 运行到应用退出，返回它的退出码。
func Run(args []string) (int, error) {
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
