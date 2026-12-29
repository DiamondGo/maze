package fsx_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"maze/internal/fsx"
	"maze/internal/testutil"
)

func TestPathJSON(t *testing.T) {
	for _, p := range []string{"普通/文件.txt", "bad\xff\xfename", "a\nb", "\x01x"} {
		b, err := json.Marshal([]fsx.Path{fsx.Path(p)})
		testutil.Must(t, err)
		var m []fsx.Path
		testutil.Must(t, json.Unmarshal(b, &m))
		if m[0] != fsx.Path(p) {
			t.Errorf("%q 往返后变成 %q", p, m)
		}
	}
}

func TestShowEscapes(t *testing.T) {
	for in, want := range map[string]string{
		"报告.txt": "报告.txt", "a\x1b[2Kb": `a\x1b[2Kb`, "x\u202ey": `x\u202ey`, "\xff": `\xff`, "a\rb": `a\x0db`,
	} {
		if got := fsx.Show(in); got != want {
			t.Errorf("Show(%q) = %q，应为 %q", in, got, want)
		}
	}
}

// 应用在自己的目录里放链接，指向外面的文件：任何操作都不能穿过去。
func TestRefusesSymlinks(t *testing.T) {
	d := testutil.Dir(t)
	testutil.Write(t, d+"/outside/secret", "s")
	testutil.Must(t, os.Mkdir(d+"/in", 0o755))
	testutil.Must(t, os.Symlink("../outside", d+"/in/link"))
	testutil.Must(t, os.Symlink("../outside/secret", d+"/in/file"))
	testutil.Write(t, d+"/in/x", "x")

	unsafe := map[string]error{}
	_, unsafe["stat"] = fsx.Stat(d+"/in", "link/secret")
	_, unsafe["open"] = fsx.Open(d+"/in", "link/secret")
	_, unsafe["open 末尾是链接"] = fsx.Open(d+"/in", "file")
	_, unsafe["copy"] = fsx.Copy(d+"/in", "file", d+"/copied")
	unsafe["mkdir"] = fsx.MkdirAll(d+"/in", "link/new")
	unsafe["unlink"] = fsx.Unlink(d+"/in", "link/secret")
	unsafe["rename"] = fsx.Rename(d+"/in", "x", d+"/in", "link/x", fsx.NoReplace, true)
	for op, err := range unsafe {
		if !errors.Is(err, fsx.ErrUnsafe) {
			t.Errorf("%s 应该被拒绝，得到 %v", op, err)
		}
	}
	for _, p := range []string{"../outside/secret", "/etc/passwd", "a//b", ""} {
		if _, err := fsx.Stat(d+"/in", p); err == nil {
			t.Errorf("路径 %q 应该被拒绝", p)
		}
	}
	m, err := fsx.Scan(d + "/in")
	testutil.Must(t, err)
	if len(m) != 3 || m["link"].Kind != fsx.Link {
		t.Errorf("Scan 不应进入链接：%v", m)
	}
	testutil.Must(t, fsx.RemoveTree(d, "in"))
	if b, err := os.ReadFile(d + "/outside/secret"); err != nil || string(b) != "s" {
		t.Errorf("删除时穿过了链接：%v", err)
	}
}

func TestRemoveTreeLockedDirs(t *testing.T) {
	d := testutil.Dir(t)
	testutil.Write(t, d+"/x/locked/f", "1")
	testutil.Must(t, os.Chmod(d+"/x/locked", 0))
	testutil.Must(t, fsx.RemoveTree(d, "x"))
	if _, err := os.Lstat(filepath.Join(d, "x")); !os.IsNotExist(err) {
		t.Error("没有删掉")
	}
}
