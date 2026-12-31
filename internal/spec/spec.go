// Package spec 解析和校验 YAML 对象。不认识的字段一律报错：
// 拼错一个权限字段不能被悄悄忽略。
package spec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"maze/internal/fsx"

	"sigs.k8s.io/yaml"
)

type Meta struct {
	Name string `json:"name"`
}

// Object 是一个已校验的对象。HomeDir、App、Policy 三者只有一个非空。
type Object struct {
	Kind     string `json:"kind"`
	Metadata Meta   `json:"metadata"`
	Spec     any    `json:"spec"`
}

type HomeDir struct {
	Path   string `json:"path"`
	Node   string `json:"node,omitempty"` // 为多机预留
	Accept []Rule `json:"accept,omitempty"`
}

type Rule struct {
	From  string   `json:"from"`
	Paths []string `json:"paths,omitempty"`
	Merge string   `json:"merge"`
}

type App struct {
	Image   string            `json:"image"`
	Command []string          `json:"command,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Mounts  []Mount           `json:"mounts,omitempty"`
	Cache   []string          `json:"cache,omitempty"`
	State   State             `json:"state,omitzero"`
	Limits  Limits            `json:"limits,omitzero"`
	// 以下三项只在 k3s 上有效。没有声明的访问一律禁止
	Internet string    `json:"internet,omitempty"` // none（默认）或 any
	Listen   []int     `json:"listen,omitempty"`
	Connect  []Connect `json:"connect,omitempty"`
	// 以下字段原型还不支持
	Devices []string `json:"devices,omitempty"`
	Sandbox string   `json:"sandbox,omitempty"`
}

type State struct {
	Retention Policy `json:"retention,omitzero"`
}

type Mount struct {
	Dir     string `json:"dir"`
	Mode    string `json:"mode"`
	At      string `json:"at,omitempty"`
	SubPath string `json:"subPath,omitempty"`
}

type Limits struct {
	Memory string  `json:"memory,omitempty"`
	CPUs   float64 `json:"cpus,omitempty"`
	Pids   int     `json:"pids,omitempty"`
}

// Connect 让应用用 127.0.0.1:<Local()> 或 <App>:<Port> 访问另一个应用。
type Connect struct {
	App  string `json:"app"`
	Port int    `json:"port"`
	As   int    `json:"as,omitempty"` // 本地端口，默认和 Port 相同
}

// Local 是这个连接在本应用的 127.0.0.1 上占用的端口。
func (c Connect) Local() int {
	if c.As != 0 {
		return c.As
	}
	return c.Port
}

// Policy 的空字段表示"沿用上一级"。
type Policy struct {
	IdleArchiveAfter string `json:"idleArchiveAfter,omitempty"`
	TrashDeleteAfter string `json:"trashDeleteAfter,omitempty"`
	UndoKeep         string `json:"undoKeep,omitempty"`
	CacheOnRemove    string `json:"cacheOnRemove,omitempty"`
}

var DefaultPolicy = Policy{IdleArchiveAfter: "90d", TrashDeleteAfter: "30d", UndoKeep: "30d", CacheOnRemove: "delete"}

// Over 用 o 里非空的字段覆盖 p。
func (p Policy) Over(o Policy) Policy {
	set := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	set(&p.IdleArchiveAfter, o.IdleArchiveAfter)
	set(&p.TrashDeleteAfter, o.TrashDeleteAfter)
	set(&p.UndoKeep, o.UndoKeep)
	set(&p.CacheOnRemove, o.CacheOnRemove)
	return p
}

func (p Policy) check(what string) error {
	for _, v := range []string{p.IdleArchiveAfter, p.TrashDeleteAfter, p.UndoKeep} {
		if v != "" {
			if _, _, err := Duration(v); err != nil {
				return fmt.Errorf("%s：%w", what, err)
			}
		}
	}
	if !slices.Contains([]string{"", "delete", "keep"}, p.CacheOnRemove) {
		return fmt.Errorf("%s：cacheOnRemove 只能是 delete 或 keep", what)
	}
	return nil
}

// Duration 解析 90d、12h 等；never 返回 ok=false。
func Duration(s string) (d time.Duration, ok bool, err error) {
	if s == "never" {
		return 0, false, nil
	}
	units := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour}
	if len(s) > 1 {
		if n, e := strconv.ParseUint(s[:len(s)-1], 10, 16); e == nil && units[s[len(s)-1]] > 0 {
			return time.Duration(n) * units[s[len(s)-1]], true, nil
		}
	}
	return 0, false, fmt.Errorf("期限 %q 应写成 90d、12h 或 never", s)
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?$`)

func CheckName(n string) error {
	if !nameRE.MatchString(n) {
		return fmt.Errorf("名字 %q 只能用小写字母、数字和连字符", n)
	}
	return nil
}

// ImageSource 去掉标签和摘要，只留镜像来源，用来判断是不是同一个应用。
func ImageSource(image string) string {
	image, _, _ = strings.Cut(image, "@")
	i := strings.LastIndexByte(image, '/') + 1
	last, _, _ := strings.Cut(image[i:], ":")
	return image[:i] + last
}

var docSep = regexp.MustCompile(`(?m)^---\s*$`)

// Load 解析一个或多个 YAML 文档。
func Load(text []byte) ([]Object, error) {
	var out []Object
	for _, doc := range docSep.Split(string(text), -1) {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		o, err := parse([]byte(doc))
		if err != nil {
			return nil, err
		}
		if o != nil {
			out = append(out, *o)
		}
	}
	return out, nil
}

func strict(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

func parse(doc []byte) (*Object, error) {
	j, err := yaml.YAMLToJSONStrict(doc)
	if err != nil {
		return nil, err
	}
	if string(j) == "null" { // 只有注释
		return nil, nil
	}
	var raw struct {
		Kind     string          `json:"kind"`
		Metadata Meta            `json:"metadata"`
		Spec     json.RawMessage `json:"spec"`
	}
	if err := strict(j, &raw); err != nil {
		return nil, err
	}
	what := raw.Kind + "/" + raw.Metadata.Name
	if err := CheckName(raw.Metadata.Name); err != nil {
		return nil, fmt.Errorf("%s：%w", raw.Kind, err)
	}
	if raw.Spec == nil {
		raw.Spec = []byte("{}")
	}
	o := &Object{Kind: raw.Kind, Metadata: raw.Metadata}
	switch raw.Kind {
	case "HomeDir":
		s := &HomeDir{}
		o.Spec = s
		if err = strict(raw.Spec, s); err == nil {
			err = s.check()
		}
	case "App":
		s := &App{}
		o.Spec = s
		if err = strict(raw.Spec, s); err == nil {
			err = s.Check()
		}
	case "MazePolicy":
		s := &Policy{}
		o.Spec = s
		if err = strict(raw.Spec, s); err == nil {
			err = s.check(what)
		}
	default:
		err = fmt.Errorf("不认识的 kind")
	}
	if err != nil {
		return nil, fmt.Errorf("%s：%w", what, err)
	}
	return o, nil
}

func (h *HomeDir) check() error {
	if h.Path == "" {
		return fmt.Errorf("缺少 path")
	}
	for _, r := range h.Accept {
		if r.From == "" || !slices.Contains([]string{"auto", "review", "reject"}, r.Merge) {
			return fmt.Errorf("accept 的每条规则都要有 from，且 merge 只能是 auto、review 或 reject")
		}
	}
	return nil
}

// Check 校验一个应用声明。
func (a *App) Check() error {
	if a.Image == "" || strings.HasPrefix(a.Image, "-") {
		return fmt.Errorf("缺少 image，或 image 不合法")
	}
	for _, m := range a.Mounts {
		if !slices.Contains([]string{"ro", "cow", "propose", "rw"}, m.Mode) {
			return fmt.Errorf("挂载 %q 的 mode 只能是 ro、cow、propose 或 rw", m.Dir)
		}
		for _, p := range []string{m.At, m.SubPath} {
			if p != "" {
				if err := fsx.Check(p); err != nil {
					return err
				}
			}
		}
	}
	for _, c := range a.Cache {
		if err := fsx.Check(c); err != nil {
			return err
		}
	}
	if _, err := Bytes(a.Limits.Memory); err != nil {
		return fmt.Errorf("limits.memory：%w", err)
	}
	if a.Limits.CPUs < 0 || a.Limits.Pids < 0 {
		return fmt.Errorf("limits 不能是负数")
	}
	if !slices.Contains([]string{"", "none", "any"}, a.Internet) {
		return fmt.Errorf("internet 只能是 none 或 any")
	}
	port := func(p int) error {
		if p < 1 || p > 65535 {
			return fmt.Errorf("端口 %d 不合法", p)
		}
		return nil
	}
	for i, p := range a.Listen {
		if err := port(p); err != nil {
			return err
		}
		if slices.Contains(a.Listen[:i], p) {
			return fmt.Errorf("listen 里的端口 %d 重复了", p)
		}
	}
	for i, c := range a.Connect {
		if err := CheckName(c.App); err != nil {
			return fmt.Errorf("connect：%w", err)
		}
		for _, p := range []int{c.Port, c.Local()} {
			if err := port(p); err != nil {
				return err
			}
		}
		// 每个连接都要占用本应用 127.0.0.1 上的一个端口
		clash := ""
		if slices.Contains(a.Listen, c.Local()) {
			clash = "应用自己的 listen "
		}
		for _, o := range a.Connect[:i] {
			if o.Local() == c.Local() {
				clash = fmt.Sprintf("到 %s:%d 的连接", o.App, o.Port)
			}
		}
		if clash != "" {
			return fmt.Errorf("到 %s:%d 的连接和%s都要用 127.0.0.1:%d，请用 as 换一个本地端口，例如 {app: %s, port: %d, as: %d}",
				c.App, c.Port, clash, c.Local(), c.App, c.Port, c.Port%50000+10000)
		}
	}
	// 沙箱和设备不能"声明了却没生效"，直接拒绝。
	if len(a.Devices) > 0 {
		return fmt.Errorf("原型还不支持 devices")
	}
	if a.Sandbox != "" && a.Sandbox != "default" {
		return fmt.Errorf("原型还不支持 sandbox")
	}
	return a.State.Retention.check("retention")
}

var sizeRE = regexp.MustCompile(`^([0-9]{1,12})([kmgt]?)(i?b?)$`)

// Bytes 解析 512m、2g、2Gi 等大小，单位都按 1024 进制。空字符串返回 0。
func Bytes(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	m := sizeRE.FindStringSubmatch(strings.ToLower(s))
	if m == nil {
		return 0, fmt.Errorf("大小 %q 应写成 512m、2g 等", s)
	}
	n, _ := strconv.ParseInt(m[1], 10, 64) // 最多 12 位，不会溢出
	shift := 0
	if m[2] != "" {
		shift = 10 * (1 + strings.Index("kmgt", m[2]))
	}
	if n > 1<<50>>shift || n<<shift < 6<<20 { // 6 MB 是 docker 的下限，也能挡住漏写单位
		return 0, fmt.Errorf("大小 %q 太大或太小，至少 6m", s)
	}
	return n << shift, nil
}

// Verdict 返回 app 改动 path 时适用的规则，没有匹配时为 review。
func (h *HomeDir) Verdict(app, path string) string {
	for _, r := range h.Accept {
		if r.From != "*" && r.From != app {
			continue
		}
		if len(r.Paths) == 0 || slices.ContainsFunc(r.Paths, func(p string) bool { return Glob(p, path) }) {
			return r.Merge
		}
	}
	return "review"
}

// Glob：* 不跨目录，** 跨目录。
func Glob(pattern, path string) bool {
	var b strings.Builder
	b.WriteString(`(?s)^`)
	for p := pattern; p != ""; {
		switch {
		case strings.HasPrefix(p, "**/"):
			b.WriteString(`(?:.*/)?`)
			p = p[3:]
		case strings.HasPrefix(p, "**"):
			b.WriteString(`.*`)
			p = p[2:]
		case p[0] == '*':
			b.WriteString(`[^/]*`)
			p = p[1:]
		case p[0] == '?':
			b.WriteString(`[^/]`)
			p = p[1:]
		default:
			i := strings.IndexAny(p, "*?")
			if i < 0 {
				i = len(p)
			}
			b.WriteString(regexp.QuoteMeta(p[:i]))
			p = p[i:]
		}
	}
	re, err := regexp.Compile(b.String() + `$`)
	return err == nil && re.MatchString(path)
}
