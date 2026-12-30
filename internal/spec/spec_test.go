package spec

import (
	"os"
	"regexp"
	"testing"
)

func TestRejects(t *testing.T) {
	for name, y := range map[string]string{
		"拼错字段":    "kind: App\nmetadata: {name: a}\nspec: {image: x, mount: []}",
		"重复字段":    "kind: App\nmetadata: {name: a}\nspec: {image: x, image: y}",
		"名字带路径":   "kind: App\nmetadata: {name: ../a}\nspec: {image: x}",
		"挂载点越界":   "kind: App\nmetadata: {name: a}\nspec: {image: x, mounts: [{dir: d, mode: ro, at: ../x}]}",
		"模式不对":    "kind: App\nmetadata: {name: a}\nspec: {image: x, mounts: [{dir: d, mode: r}]}",
		"规则不对":    "kind: HomeDir\nmetadata: {name: a}\nspec: {path: x, accept: [{from: b, merge: yes}]}",
		"沙箱未支持":   "kind: App\nmetadata: {name: a}\nspec: {image: x, sandbox: gvisor}",
		"期限不对":    "kind: MazePolicy\nmetadata: {name: a}\nspec: {undoKeep: 3 weeks}",
		"镜像像选项":   "kind: App\nmetadata: {name: a}\nspec: {image: --privileged}",
		"未知 kind": "kind: Pod\nmetadata: {name: a}\nspec: {}",
	} {
		if _, err := Load([]byte(y)); err == nil {
			t.Errorf("%s：应该报错", name)
		}
	}
}

func TestHelpers(t *testing.T) {
	for in, want := range map[string]string{"alpine:3": "alpine", "r.local:5000/a/b:1.0": "r.local:5000/a/b",
		"x/y@sha256:ab": "x/y", "r:5000/z": "r:5000/z"} {
		if got := ImageSource(in); got != want {
			t.Errorf("ImageSource(%q) = %q", in, got)
		}
	}
	for _, c := range []struct {
		p, s string
		ok   bool
	}{{"receipts/**", "receipts/a/b.pdf", true}, {"receipts/**", "receipts", false}, {"*.txt", "a/b.txt", false},
		{"**/*.txt", "b.txt", true}, {"**/*.txt", "a/c/b.txt", true}, {"a?.md", "ab.md", true}, {"a.b", "axb", false}} {
		if Glob(c.p, c.s) != c.ok {
			t.Errorf("Glob(%q, %q) 应为 %v", c.p, c.s, c.ok)
		}
	}
}

// DESIGN.md 里的例子应当能解析，未实现的字段除外。
func TestPolicyExampleInDesign(t *testing.T) {
	b, err := os.ReadFile("../../DESIGN.md")
	if err != nil {
		t.Skip(err)
	}
	m := regexp.MustCompile("(?s)```yaml\n(kind: MazePolicy.*?)```").FindSubmatch(b)
	if m == nil {
		t.Fatal("没有找到 MazePolicy 的例子")
	}
	if _, err := Load(m[1]); err != nil {
		t.Error(err)
	}
}

func TestAppLimitsAndNetwork(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "512m": 512 << 20, "2g": 2 << 30, "2Gi": 2 << 30, "2GB": 2 << 30, "1073741824": 1 << 30} {
		if n, err := Bytes(in); err != nil || n != want {
			t.Errorf("Bytes(%q) = %d, %v", in, n, err)
		}
	}
	for _, in := range []string{"2", "2x", "-1g", "1.5g", "999999999999t", "g"} {
		if n, err := Bytes(in); err == nil {
			t.Errorf("Bytes(%q) = %d，应该报错", in, n)
		}
	}
	app := func(s string) error {
		_, err := Load([]byte("kind: App\nmetadata: {name: a}\nspec: {image: x, " + s + "}"))
		return err
	}
	for _, s := range []string{"internet: any", "internet: none", "listen: [80, 443]", "connect: [{app: db, port: 5432}]",
		"listen: [80], connect: [{app: b, port: 80, as: 8080}, {app: c, port: 81}, {app: b, port: 82}]", "limits: {memory: 1g, cpus: 0.5}"} {
		if err := app(s); err != nil {
			t.Errorf("%s：%v", s, err)
		}
	}
	for _, s := range []string{"internet: yes", "internet: lan", "listen: [0]", "listen: [65536]", "listen: [80, 80]", "connect: [{app: db}]",
		"connect: [{app: ../x, port: 1}]", "connect: [{app: db, port: 1, as: 70000}]", "connect: [{app: db, port: 1, as: -1}]",
		// 两个连接，或者连接和自己的服务，不能用同一个本地端口
		"connect: [{app: b, port: 80}, {app: c, port: 80}]", "connect: [{app: b, port: 80}, {app: c, port: 81, as: 80}]", "listen: [80], connect: [{app: b, port: 80}]",
		"limits: {memory: 1}", "limits: {cpus: -1}"} {
		if app(s) == nil {
			t.Errorf("应该拒绝 %s", s)
		}
	}
}
