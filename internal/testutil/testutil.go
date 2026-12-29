// Package testutil 提供测试用的目录和真实的 overlay 挂载（在用户命名空间里，不需要 root）。
package testutil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"maze/internal/fsx"
	"maze/internal/spec"
	"maze/internal/store"
)

// Dir 在项目的 .test-tmp 下建临时目录。/tmp 往往是 tmpfs，而这里要测的是真实分区。
func Dir(t testing.TB) string {
	t.Helper()
	wd, err := os.Getwd()
	Must(t, err)
	for !exists(filepath.Join(wd, "go.mod")) {
		wd = filepath.Dir(wd)
	}
	base := filepath.Join(wd, ".test-tmp")
	Must(t, os.MkdirAll(base, 0o755))
	d, err := os.MkdirTemp(base, "t-")
	Must(t, err)
	t.Cleanup(func() {
		if err := fsx.RemoveTree(base, filepath.Base(d)); err != nil {
			t.Errorf("清理测试目录失败：%v", err)
		}
	})
	return d
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func Must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Store 建一个初始化好的目录，并应用 yaml。
func Store(t testing.TB, yaml string, dirs ...string) *store.Store {
	t.Helper()
	root := Dir(t)
	for _, d := range dirs {
		Must(t, os.MkdirAll(filepath.Join(root, d), 0o755))
	}
	s, err := store.Init(root)
	Must(t, err)
	Must(t, Apply(s, yaml))
	return s
}

func Apply(s *store.Store, yaml string) error {
	objs, err := spec.Load([]byte(yaml))
	if err != nil {
		return err
	}
	for _, o := range objs {
		if _, err := s.Apply(o, false); err != nil {
			return err
		}
		if a, ok := o.Spec.(*spec.App); ok {
			if m, _ := s.Meta(o.Metadata.Name); m == nil {
				err = s.SaveMeta(o.Metadata.Name, &store.AppMeta{Source: spec.ImageSource(a.Image), Image: a.Image, Phase: "Active", Created: s.Now()})
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func Write(t testing.TB, path, data string) {
	t.Helper()
	Must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	Must(t, os.WriteFile(path, []byte(data), 0o644))
}

// Tree 返回 {路径: 内容}，用来比较两棵目录树。目录以 / 结尾，权限不是 0644 的文件附上权限。
func Tree(t testing.TB, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	Must(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case rel == ".":
		case d.IsDir():
			if d.Name() == ".maze" {
				return fs.SkipDir
			}
			out[rel+"/"] = ""
		case d.Type()&fs.ModeSymlink != 0:
			l, _ := os.Readlink(p)
			out[rel] = "-> " + l
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			st, _ := d.Info()
			if out[rel] = string(b); st.Mode().Perm() != 0o644 {
				out[rel] += fmt.Sprintf(" [%o]", st.Mode().Perm())
			}
		}
		return nil
	}))
	return out
}

// Op 是在挂载期间的一次操作。Who 为 owner 时直接改底层目录，否则通过 overlay。
type Op struct{ Who, Do, Path, Arg string }

const childEnv = "MAZE_TEST_OVERLAY"

type job struct {
	Lower, Upper, Work, Mnt string
	Ops                     []Op
}

// Main 供 TestMain 调用。测试程序会把自己作为子进程再启动一次来挂载 overlay。
func Main(m *testing.M) {
	if os.Getenv(childEnv) == "" {
		os.Exit(m.Run())
	}
	var j job
	err := json.NewDecoder(os.Stdin).Decode(&j)
	if err == nil {
		err = j.run()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func (j *job) run() error {
	opt := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,userxattr,redirect_dir=nofollow", j.Lower, j.Upper, j.Work)
	if err := syscall.Mount("overlay", j.Mnt, "overlay", 0, opt); err != nil {
		return fmt.Errorf("挂载 overlay：%w", err)
	}
	for _, o := range j.Ops {
		root := j.Mnt
		if o.Who == "owner" {
			root = j.Lower
		}
		if err := o.do(root); err != nil {
			return fmt.Errorf("%+v：%w", o, err)
		}
	}
	return syscall.Unmount(j.Mnt, 0)
}

func (o Op) do(root string) error {
	p := filepath.Join(root, o.Path)
	switch o.Do {
	case "write": // 原地改写
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return os.WriteFile(p, []byte(o.Arg), 0o644)
	case "save": // 写临时文件再改名，多数编辑器这样保存
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p+".swp", []byte(o.Arg), 0o644); err != nil {
			return err
		}
		return os.Rename(p+".swp", p)
	case "del":
		return os.RemoveAll(p)
	case "mkdir":
		return os.MkdirAll(p, 0o755)
	case "mv":
		return os.Rename(p, filepath.Join(root, o.Arg))
	case "link":
		return os.Symlink(o.Arg, p)
	case "chmod":
		return os.Chmod(p, 0o755)
	case "read":
		os.ReadFile(p)
		return nil
	case "dump": // 把应用看到的内容复制出来，供测试比较
		return exec.Command("cp", "-a", root+"/.", o.Arg).Run()
	}
	return fmt.Errorf("未知操作")
}

// Session 模拟应用运行一次：挂载、依次执行 ops、卸载。
func Session(t testing.TB, lower, upper, work string, ops ...Op) {
	t.Helper()
	mnt := filepath.Join(filepath.Dir(upper), "mnt")
	Must(t, os.MkdirAll(mnt, 0o755))
	in, err := json.Marshal(job{lower, upper, work, mnt, ops})
	Must(t, err)
	exe, err := os.Executable()
	Must(t, err)
	c := exec.Command(exe)
	c.Env = append(os.Environ(), childEnv+"=1")
	c.Stdin = bytes.NewReader(in)
	c.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("overlay 会话失败：%v\n%s", err, strings.TrimSpace(string(out)))
	}
}
