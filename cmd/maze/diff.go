package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"maze/internal/fsx"
	"maze/internal/spec"
	"maze/internal/store"
)

type mount = spec.Mount

func loadObjects(b []byte) ([]spec.Object, error) { return spec.Load(b) }

func newMeta(s *store.Store, a *spec.App) *store.AppMeta {
	return &store.AppMeta{Source: spec.ImageSource(a.Image), Image: a.Image, Phase: "Active", Created: s.Now(), Retention: a.State.Retention}
}

const maxLines = 200

// readText 读取文本文件。不存在时返回空内容；二进制或太大时 ok 为 false。
func readText(root, rel string) (b []byte, ok bool) {
	if s, err := fsx.Stat(root, rel); err != nil || s == nil {
		return nil, true
	}
	f, err := fsx.Open(root, rel)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	b, err = io.ReadAll(io.LimitReader(f, 1<<20+1))
	return b, err == nil && len(b) <= 1<<20 && utf8.Valid(b) && !bytes.ContainsRune(b, 0)
}

// printDiff 显示主人版本和应用版本的差异。内容由应用控制，必须转义后再输出。
func printDiff(oldRoot, oldRel, newRoot, newRel string) {
	a, ok1 := readText(oldRoot, oldRel)
	b, ok2 := readText(newRoot, newRel)
	if !ok1 || !ok2 {
		say("  （二进制或超过 1 MB，不显示内容）")
		return
	}
	dir, err := os.MkdirTemp("", "maze-diff-")
	if err != nil {
		say("  （无法显示差异：%v）", err)
		return
	}
	defer os.RemoveAll(dir)
	pa, pb := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if os.WriteFile(pa, a, 0o600) != nil || os.WriteFile(pb, b, 0o600) != nil {
		say("  （无法显示差异）")
		return
	}
	out, _ := exec.Command("diff", "-u", "--label", "主人", "--label", "应用", pa, pb).Output() // 有差异时退出码为 1
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	for i, l := range lines {
		if i == maxLines {
			say("  ……还有 %d 行没有显示", len(lines)-maxLines)
			break
		}
		parts := strings.Split(l, "\t")
		for i := range parts {
			parts[i] = fsx.Show(parts[i])
		}
		say("  %s", strings.Join(parts, "\t"))
	}
}
