// Package fsx 是文件操作的底层。
//
// 改动层（upper）和 AppState 的内容由应用控制，按不可信处理：所有路径都由内核
// （openat2）保证不经过符号链接、不离开给定的根目录，避免应用借链接让 maze 读写到外面。
package fsx

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	NoReplace = unix.RENAME_NOREPLACE
	Exchange  = unix.RENAME_EXCHANGE
)

// ErrUnsafe 表示路径中途出现了符号链接或非目录。
var ErrUnsafe = errors.New("路径中途不是真实目录")

// Path 是可以安全存进 JSON 的文件路径。Linux 文件名可以是任意字节，
// 而 encoding/json 会悄悄改掉非 UTF-8 的字节，所以这种路径用 NUL 前缀加 base64 表示。
// 不要用作 map 的键：encoding/json 对字符串类型的键不调用 MarshalText。
type Path string

func (p Path) MarshalText() ([]byte, error) {
	if utf8.ValidString(string(p)) {
		return []byte(p), nil
	}
	return []byte("\x00" + base64.StdEncoding.EncodeToString([]byte(p))), nil
}

func (p *Path) UnmarshalText(b []byte) error {
	if len(b) > 0 && b[0] == 0 {
		d, err := base64.StdEncoding.DecodeString(string(b[1:]))
		*p = Path(d)
		return err
	}
	*p = Path(b)
	return nil
}

// Show 转义控制字符和不可见字符，防止文件名或内容伪造终端输出。
func Show(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n <= 1:
			fmt.Fprintf(&b, "\\x%02x", s[i])
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x80:
			fmt.Fprintf(&b, "\\x%02x", r)
		default:
			fmt.Fprintf(&b, "\\u%04x", r)
		}
		i += n
	}
	return b.String()
}

// Check 检查相对路径是否规范。
func Check(rel string) error {
	for _, p := range strings.Split(rel, "/") {
		if p == "" || p == "." || p == ".." || strings.ContainsRune(p, 0) {
			return fmt.Errorf("非法路径 %q", rel)
		}
	}
	return nil
}

// ---------- 签名 ----------

// Kind 是文件类型。
type Kind byte

const (
	File     Kind = 'f'
	Dir      Kind = 'd'
	Link     Kind = 'l'
	Whiteout Kind = 'w' // overlay 的删除标记
	Other    Kind = 'o'
)

func (k Kind) MarshalText() ([]byte, error) { return []byte{byte(k)}, nil }
func (k *Kind) UnmarshalText(b []byte) error {
	if len(b) != 1 {
		return fmt.Errorf("文件类型 %q 不合法", b)
	}
	*k = Kind(b[0])
	return nil
}

// Sig 用来判断文件有没有被动过。
type Sig struct {
	Kind  Kind   `json:"k"`
	Ino   uint64 `json:"i"`
	Size  int64  `json:"s"`
	Mtime int64  `json:"m"`
	Ctime int64  `json:"c"`
	Mode  uint32 `json:"p"`
}

func sigOf(st *unix.Stat_t) Sig {
	s := Sig{Ino: st.Ino, Size: st.Size, Mtime: st.Mtim.Nano(), Ctime: st.Ctim.Nano(), Mode: st.Mode & 0o7777, Kind: Other}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		s.Kind = File
	case unix.S_IFDIR:
		s.Kind = Dir
	case unix.S_IFLNK:
		s.Kind = Link
	case unix.S_IFCHR:
		if st.Rdev == 0 {
			s.Kind = Whiteout
		}
	}
	return s
}

// Same 要求完全一致；任一为 nil 时为 false。
func Same(a, b *Sig) bool { return a != nil && b != nil && *a == *b }

// SameLoose 忽略 ctime：改名和交换本身就会改变 ctime。
func SameLoose(a, b *Sig) bool {
	if a == nil || b == nil {
		return false
	}
	x, y := *a, *b
	x.Ctime, y.Ctime = 0, 0
	return x == y
}

// ---------- 打开 ----------

func openRoot(root string) (int, error) {
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: root, Err: err}
	}
	return fd, nil
}

// openBeneath 打开 root 之下的 rel，由内核拒绝任何符号链接。
func openBeneath(root, rel string, flags int) (int, error) {
	rfd, err := openRoot(root)
	if err != nil {
		return -1, err
	}
	defer unix.Close(rfd)
	how := unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS}
	for {
		fd, err := unix.Openat2(rfd, rel, &how)
		switch {
		case err == unix.EAGAIN || err == unix.EINTR:
			continue
		case err == unix.ELOOP || err == unix.ENOTDIR || err == unix.EXDEV:
			return -1, fmt.Errorf("%s：%w", Show(rel), ErrUnsafe)
		case err != nil:
			return -1, &os.PathError{Op: "open", Path: filepath.Join(root, rel), Err: err}
		}
		return fd, nil
	}
}

// at 打开 rel 的父目录，对 (父目录 fd, 文件名) 执行 fn。
func at(root, rel string, create bool, fn func(dir int, name string) error) error {
	if err := Check(rel); err != nil {
		return err
	}
	dir, name := ".", rel
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		dir, name = rel[:i], rel[i+1:]
		if create {
			if err := MkdirAll(root, dir); err != nil {
				return err
			}
		}
	}
	fd, err := openBeneath(root, dir, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := fn(fd, name); err != nil {
		if en, ok := err.(unix.Errno); ok {
			return &os.PathError{Op: "访问", Path: filepath.Join(root, rel), Err: en}
		}
		return err
	}
	return nil
}

// Stat 返回签名；不存在时返回 nil, nil。
func Stat(root, rel string) (*Sig, error) {
	var st unix.Stat_t
	err := at(root, rel, false, func(d int, n string) error { return unix.Fstatat(d, n, &st, unix.AT_SYMLINK_NOFOLLOW) })
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s := sigOf(&st)
	return &s, nil
}

func Readlink(root, rel string) (target string, err error) {
	err = at(root, rel, false, func(d int, n string) error {
		b := make([]byte, 4096)
		m, e := unix.Readlinkat(d, n, b)
		if e != nil {
			return e
		}
		target = string(b[:m])
		return nil
	})
	return
}

// Open 只打开普通文件。O_NONBLOCK 防止被管道文件卡住。
func Open(root, rel string) (*os.File, error) {
	if err := Check(rel); err != nil {
		return nil, err
	}
	fd, err := openBeneath(root, rel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), filepath.Join(root, rel))
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s 不是普通文件", Show(rel))
	}
	return f, nil
}

func Hash(root, rel string) (string, error) {
	f, err := Open(root, rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}

// Copy 把 root/rel 复制为新文件 dst（必须不存在）并落盘，返回 sha256。dst 由 maze 控制。
func Copy(root, rel, dst string) (string, error) {
	f, err := Open(root, rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer out.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), f); err != nil {
		return "", err
	}
	if err := out.Sync(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), out.Close()
}

// ---------- 修改 ----------

// MkdirAll 逐级建目录，拒绝经过符号链接。
func MkdirAll(root, rel string) error {
	if err := Check(rel); err != nil {
		return err
	}
	parts := strings.Split(rel, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		err := at(root, p, false, func(d int, n string) error { return unix.Mkdirat(d, n, 0o755) })
		if errors.Is(err, os.ErrExist) {
			s, e := Stat(root, p)
			if e != nil {
				return e
			}
			if s == nil || s.Kind != Dir {
				return fmt.Errorf("%s：%w", Show(p), ErrUnsafe)
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}

// Touch 建一个空文件（已存在则不动）。
func Touch(root, rel string) error {
	err := at(root, rel, true, func(d int, n string) error {
		fd, e := unix.Openat(d, n, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
		if e == nil {
			unix.Close(fd)
		}
		return e
	})
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

func Rename(srcRoot, src, dstRoot, dst string, flags uint, create bool) error {
	return at(srcRoot, src, false, func(a int, an string) error {
		return at(dstRoot, dst, create, func(b int, bn string) error { return unix.Renameat2(a, an, b, bn, flags) })
	})
}

func Unlink(root, rel string) error {
	return at(root, rel, false, func(d int, n string) error { return unix.Unlinkat(d, n, 0) })
}

func Rmdir(root, rel string) error {
	return at(root, rel, false, func(d int, n string) error { return unix.Unlinkat(d, n, unix.AT_REMOVEDIR) })
}

// Chmod 只用于目录和普通文件；调用者已确认它不是符号链接。
func Chmod(root, rel string, mode uint32) error {
	fd, err := openBeneath(root, rel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Fchmod(fd, mode)
}

// MakeWhiteout 建一个 overlay 删除标记。内核允许普通用户创建。
func MakeWhiteout(root, rel string) error {
	return at(root, rel, true, func(d int, n string) error { return unix.Mknodat(d, n, unix.S_IFCHR, 0) })
}

const opaqueAttr = "user.overlay.opaque"

// IsOpaque 判断目录是否整个替换掉了下层的同名目录。
func IsOpaque(root, rel string) bool {
	fd, err := openBeneath(root, rel, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	b := make([]byte, 8)
	n, err := unix.Fgetxattr(fd, opaqueAttr, b)
	return err == nil && string(b[:n]) == "y"
}

func SetOpaque(root, rel string) error {
	fd, err := openBeneath(root, rel, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Fsetxattr(fd, opaqueAttr, []byte("y"), 0)
}

func ClearOpaque(root, rel string) error {
	fd, err := openBeneath(root, rel, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Fremovexattr(fd, opaqueAttr)
}

// CanBeUpper 判断 dir 所在分区能否存放 overlay 的改动层。
// 内核拒绝 FUSE（包括 ntfs-3g）和网络文件系统，所以只放行已知可用的几种。
func CanBeUpper(dir string) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, &os.PathError{Op: "statfs", Path: dir, Err: err}
	}
	switch uint32(st.Type) {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.F2FS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		return true, nil
	}
	return false, nil
}

// SupportsExchange 检测 dir 所在分区能否原子交换文件（合并依赖它）。
func SupportsExchange(dir string) (bool, error) {
	t, err := os.MkdirTemp(dir, ".probe-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(t)
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(t, n), nil, 0o600); err != nil {
			return false, err
		}
	}
	err = Rename(t, "a", t, "b", Exchange, false)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) {
		return false, nil
	}
	return err == nil, err
}

// ---------- 遍历和删除 ----------

// Glob 在 root 下匹配 pattern，返回完整路径。root 里的 [ 和 * 按普通字符处理：
// 直接用 filepath.Glob 时，这样的目录会什么都匹配不到，等于悄悄丢了数据。
func Glob(root, pattern string) ([]string, error) {
	m, err := fs.Glob(os.DirFS(root), pattern)
	for i, p := range m {
		m[i] = filepath.Join(root, p)
	}
	return m, err
}

// Scan 并发遍历，返回 {相对路径: 签名}，包含目录，不跟随链接。
// 读不了的目录会报错而不是跳过，否则会漏报冲突。
func Scan(root string) (map[string]Sig, error) {
	out := map[string]Sig{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var first error
	sem := make(chan struct{}, min(8, max(1, runtime.NumCPU()/2)))
	fail := func(err error) {
		mu.Lock()
		if first == nil {
			first = err
		}
		mu.Unlock()
	}
	var rec func(rel string)
	rec = func(rel string) {
		defer wg.Done()
		sem <- struct{}{}
		defer func() { <-sem }()
		at := rel
		if rel == "" {
			at = "."
		}
		fd, err := openBeneath(root, at, unix.O_RDONLY|unix.O_DIRECTORY)
		if err != nil {
			if rel == "" || !errors.Is(err, os.ErrNotExist) { // 遍历途中被删掉的目录可以忽略
				fail(err)
			}
			return
		}
		f := os.NewFile(uintptr(fd), at)
		defer f.Close()
		names, err := f.Readdirnames(-1)
		if err != nil {
			fail(err)
			return
		}
		found := make(map[string]Sig, len(names))
		for _, n := range names {
			var st unix.Stat_t
			if err := unix.Fstatat(fd, n, &st, unix.AT_SYMLINK_NOFOLLOW); err == unix.ENOENT {
				continue
			} else if err != nil {
				fail(&os.PathError{Op: "stat", Path: filepath.Join(root, rel, n), Err: err})
				return
			}
			p := n
			if rel != "" {
				p = rel + "/" + n
			}
			found[p] = sigOf(&st)
		}
		mu.Lock()
		for p, s := range found {
			out[p] = s
		}
		mu.Unlock()
		for p, s := range found {
			if s.Kind == Dir {
				wg.Add(1)
				go rec(p)
			}
		}
	}
	wg.Add(1)
	rec("")
	wg.Wait()
	return out, first
}

// RemoveTree 删除 root/rel。只由 Store.Purge 调用，它负责检查范围。
func RemoveTree(root, rel string) error {
	err := at(root, rel, false, removeAt)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func removeAt(dir int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Unlinkat(dir, name, 0)
	}
	if int(st.Uid) != os.Getuid() { // overlay 的 work/work 属于 root，且总是空的
		return unix.Unlinkat(dir, name, unix.AT_REMOVEDIR)
	}
	if st.Mode&0o700 != 0o700 {
		if err := unix.Fchmodat(dir, name, 0o700, 0); err != nil {
			return err
		}
	}
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	names, err := f.Readdirnames(-1)
	for i := 0; err == nil && i < len(names); i++ {
		err = removeAt(fd, names[i])
	}
	f.Close()
	if err != nil {
		return err
	}
	return unix.Unlinkat(dir, name, unix.AT_REMOVEDIR)
}

// ---------- JSON ----------

// WriteJSON 原子写入并落盘。
func WriteJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFile(path, b)
}

func WriteFile(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadJSON 返回文件是否存在。
func ReadJSON(path string, v any) (bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return true, fmt.Errorf("%s 已损坏：%w", path, err)
	}
	return true, nil
}
