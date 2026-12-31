// maze：按应用隔离的个人目录系统。设计见 DESIGN.md。
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"maze/internal/fsx"
	"maze/internal/layer"
	"maze/internal/life"
	"maze/internal/merge"
	"maze/internal/nodeapi"
	"maze/internal/runtime"
	"maze/internal/spec"
	"maze/internal/store"

	"golang.org/x/term"
	core "k8s.io/api/core/v1"
)

const usage = `用法：maze [--root 目录] <命令>        （也可以用环境变量 MAZE_ROOT 指定目录）

  init <目录>                            初始化一个目录，之后它相当于 $HOME
  storage add <名字> <目录>              登记另一个分区上的目录
  runtime [docker|k3s <kubeconfig>]      查看或选择用什么运行应用
                                         原来的 k3s 已经不在时加 --force
  apply -f <文件> [--adopt]              创建或更新 HomeDir、App、MazePolicy
  run <应用> [-- 命令...]                在前台运行应用，退出后清理
  start <应用>                           让应用在后台一直运行，重启后也会恢复（仅 k3s）
  stop <应用>                            停止应用
  logs <应用> [--follow]                 查看后台应用的输出（k3s）
  diff <应用>                            查看应用还没提交的改动
  submit <应用>                          提交改动
  discard <应用> <目录>                  放弃对某个目录的改动（移到回收站）
  review [编号]                          查看等待处理的提交
  review <编号> --approve [--take app|mine|both]   合并；有冲突时用 --take 选择
  review <编号> --reject                 不合并，改动留在应用里
  undo [编号] [--skip-changed]           查看或撤销合并
  rm <应用> [--keep|--archive|--discard] 卸载应用
  state                                  列出全部应用数据
  attic | trash                          列出归档 / 回收站
  attic|trash restore <编号>             恢复
  attic discard <编号>                   归档移到回收站
  search <词>                            在归档和回收站里搜索
  gc [--apply]                           查看或执行到期的清理
`

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误："+err.Error())
		code = 1
	}
	os.Exit(code)
}

type args struct {
	pos   []string
	flags map[string]string
	rest  []string // -- 之后的内容
}

// parse 允许选项出现在任意位置，不认识的选项报错。
func parse(in []string) (*args, error) {
	a := &args{flags: map[string]string{}}
	bools := []string{"--adopt", "--approve", "--reject", "--skip-changed", "--keep", "--archive", "--discard", "--apply", "--force", "--follow"}
	for i := 0; i < len(in); i++ {
		switch x := in[i]; {
		case x == "--":
			a.rest = in[i+1:]
			return a, nil
		case slices.Contains(bools, x):
			a.flags[x] = "1"
		case x == "--root" || x == "-f" || x == "--take":
			if i++; i == len(in) {
				return nil, fmt.Errorf("%s 后面要有值", x)
			}
			a.flags[x] = in[i]
		case strings.HasPrefix(x, "-"):
			return nil, fmt.Errorf("不认识的选项 %s", x)
		default:
			a.pos = append(a.pos, x)
		}
	}
	return a, nil
}

func (a *args) has(f string) bool { return a.flags[f] != "" }

func (a *args) arg(n int, what string) (string, error) {
	if len(a.pos) <= n {
		return "", fmt.Errorf("缺少参数：%s", what)
	}
	return a.pos[n], nil
}

func say(f string, v ...any) { fmt.Printf(f+"\n", v...) }

func run(argv []string) (int, error) {
	a, err := parse(argv)
	if err != nil {
		return 1, err
	}
	if len(a.pos) == 0 || a.pos[0] == "help" {
		fmt.Print(usage)
		return 0, nil
	}
	if a.pos[0] == "init" {
		dir, err := a.arg(1, "目录")
		if err != nil {
			return 1, err
		}
		s, err := store.Init(dir)
		if err == nil {
			say("已初始化 %s", s.Root)
		}
		return 0, err
	}
	if a.pos[0] == "controller" { // 由 maze 部署到集群里运行，见 internal/runtime/deploy.go
		return 0, runController(a)
	}
	root := a.flags["--root"]
	if root == "" {
		root = os.Getenv("MAZE_ROOT")
	}
	if root == "" {
		return 1, errors.New("请用 --root 或环境变量 MAZE_ROOT 指定目录")
	}
	s, err := store.Open(root)
	if err != nil {
		return 1, err
	}
	unlock, err := s.Lock()
	if err != nil {
		return 1, err
	}
	defer func() { unlock() }()
	n1, err := merge.Recover(s)
	if err != nil {
		return 1, err
	}
	n2, err := life.Recover(s)
	if err != nil {
		return 1, err
	}
	for _, n := range append(n1, n2...) {
		fmt.Fprintln(os.Stderr, "注意："+n)
	}
	// 这几个命令要等应用启动或退出。这期间不能占着全局锁，驱动准备目录时也要用它
	once := func() { unlock(); unlock = func() {} }
	switch a.pos[0] {
	case "run":
		return cmdRun(s, a, once)
	case "start":
		return 0, cmdStart(s, a, once)
	case "stop":
		return 0, cmdStop(s, a, once)
	case "prepare": // 由驱动在集群里运行
		return cmdPrepare(s, a)
	}
	cmds := map[string]func(*store.Store, *args) error{
		"storage": cmdStorage, "runtime": cmdRuntime, "logs": cmdLogs, "apply": cmdApply, "diff": cmdDiff, "submit": cmdSubmit, "discard": cmdDiscard,
		"review": cmdReview, "undo": cmdUndo, "rm": cmdRm, "state": cmdState, "attic": cmdEntries, "trash": cmdEntries,
		"search": cmdSearch, "gc": cmdGC,
	}
	f := cmds[a.pos[0]]
	if f == nil {
		return 1, fmt.Errorf("不认识的命令 %s", a.pos[0])
	}
	return 0, f(s, a)
}

// exclusive 确认应用没在运行，并在操作期间阻止它启动。
func exclusive(s *store.Store, app string) (func(), error) {
	rt, _, err := runtime.Load(s)
	if err != nil {
		return nil, err
	}
	un, err := s.LockApp(app)
	if err != nil {
		return nil, err
	}
	on, err := rt.Running(app)
	if err == nil && on {
		err = fmt.Errorf("%s 还在运行，请先退出它，或者 maze stop %s", app, app)
	}
	if err != nil {
		un()
		return nil, err
	}
	return un, nil
}

func cmdRuntime(s *store.Store, a *args) error {
	old, conf, err := runtime.Load(s)
	if err != nil {
		return err
	}
	if len(a.pos) == 1 {
		say("%s %s", conf.Kind, conf.Kubeconfig)
		return nil
	}
	next := &runtime.Config{Kind: a.pos[1]}
	if next.Kind == "k3s" {
		f, err := a.arg(2, "kubeconfig 文件")
		if err != nil {
			return err
		}
		if next.Kubeconfig, err = filepath.Abs(f); err != nil {
			return err
		}
	}
	rt, err := runtime.New(s, next)
	if err != nil {
		return err
	}
	if k, ok := rt.(*runtime.K3s); ok {
		if err := k.Verify(); err != nil {
			return err
		}
	}
	apps, err := s.Names("App")
	if err != nil {
		return err
	}
	if !a.has("--force") {
		with, err := s.AppsWithData()
		if err != nil {
			return err
		}
		// 换了运行方式就看不到原来那边还在运行的应用了，所以要先确认都已停止
		for _, app := range append(with, apps...) {
			un, err := exclusive(s, app)
			if err != nil {
				return err
			}
			un()
		}
	}
	for _, app := range apps {
		o, err := s.App(app)
		if err != nil {
			return err
		}
		notes, err := rt.Check(o)
		if err != nil {
			return fmt.Errorf("App/%s：%w", app, err)
		}
		for _, n := range notes {
			say("注意：%s：%s", app, n)
		}
	}
	if *conf != *next && !a.has("--force") {
		if err := old.Leave(); err != nil {
			return err
		}
	}
	if err := runtime.Save(s, next); err != nil {
		return err
	}
	say("已改用 %s", next.Kind)
	return syncNetwork(rt)
}

// known 返回一个已安装的应用的名字。
func known(s *store.Store, a *args) (string, error) {
	app, err := a.arg(1, "应用")
	if err != nil {
		return "", err
	}
	if len(a.pos) > 2 {
		return "", errors.New("要在应用里执行的命令请写在 -- 之后")
	}
	_, err = s.App(app)
	return app, err
}

func onK3s(s *store.Store, what string) (*runtime.K3s, error) {
	rt, _, err := runtime.Load(s)
	if err != nil {
		return nil, err
	}
	k, ok := rt.(*runtime.K3s)
	if !ok {
		return nil, fmt.Errorf("%s要用 k3s，见 maze runtime", what)
	}
	return k, nil
}

func cmdStart(s *store.Store, a *args, unlock func()) error {
	app, err := known(s, a)
	if err != nil {
		return err
	}
	if len(a.rest) > 0 {
		return errors.New("后台应用运行声明里的 command，不能另外指定命令")
	}
	k, err := onK3s(s, "在后台运行")
	if err != nil {
		return err
	}
	un, err := exclusive(s, app)
	if err != nil {
		return err
	}
	un()
	if err := k.Sync(); err != nil {
		return err
	}
	unlock()
	if err := k.Up(app); err != nil {
		return err
	}
	say("%s 已在后台运行。查看输出：maze logs %s，停止：maze stop %s", app, app, app)
	return nil
}

func cmdLogs(s *store.Store, a *args) error {
	app, err := known(s, a)
	if err != nil {
		return err
	}
	k, err := onK3s(s, "查看后台应用的输出")
	if err != nil {
		return err
	}
	return k.Logs(app, a.has("--follow"))
}

func cmdStop(s *store.Store, a *args, unlock func()) error {
	app, err := a.arg(1, "应用")
	if err != nil {
		return err
	}
	if err := spec.CheckName(app); err != nil {
		return err
	}
	rt, _, err := runtime.Load(s)
	if err != nil {
		return err
	}
	unlock()
	if err := rt.Stop(app); err != nil {
		return err
	}
	for range 50 { // 等运行它的那个 maze 也退出，之后就能马上重新启动
		var un func()
		if un, err = s.LockApp(app); err == nil {
			un()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err == nil {
		remindPending(s, app)
	}
	return err
}

func runController(a *args) error {
	var t runtime.Site
	arg, err := a.arg(1, "参数")
	if err == nil {
		err = json.Unmarshal([]byte(arg), &t)
	}
	if err != nil {
		return err
	}
	return runtime.RunController(t)
}

// cmdPrepare 是 CSI 驱动的子进程，见 cmd/maze-csi。
func cmdPrepare(s *store.Store, a *args) (int, error) {
	var r nodeapi.Request
	arg, err := a.arg(1, "参数")
	if err == nil {
		err = json.Unmarshal([]byte(arg), &r)
	}
	var src nodeapi.Source
	var note string
	if err == nil {
		var pod *core.Pod
		if pod, err = runtime.FindPod(r); err == nil {
			src, note, err = runtime.Provide(s, r, pod)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		switch {
		case errors.Is(err, runtime.ErrRefused):
			return nodeapi.ExitRefused, nil
		case errors.Is(err, runtime.ErrRetry):
			return nodeapi.ExitRetry, nil
		}
		return 1, nil
	}
	if note != "" {
		fmt.Fprintln(os.Stderr, note)
	}
	return 0, json.NewEncoder(os.Stdout).Encode(src)
}

func cmdStorage(s *store.Store, a *args) error {
	if len(a.pos) != 4 || a.pos[1] != "add" {
		return errors.New("用法：maze storage add <名字> <目录>")
	}
	if err := s.AddStorage(a.pos[2], a.pos[3]); err != nil {
		return err
	}
	ok, err := s.CanBeUpper(a.pos[3])
	if err == nil && !ok {
		say("已登记。注意：这个分区的文件系统不能存放应用的改动，它们会放在 %s", s.Pool)
	} else if err == nil {
		say("已登记。应用对这个分区上的目录的改动，会放在 %s/.maze", strings.TrimSuffix(a.pos[3], "/"))
	}
	return err
}

func cmdApply(s *store.Store, a *args) error {
	var b []byte
	var err error
	if f := a.flags["-f"]; f == "-" {
		b, err = io.ReadAll(os.Stdin)
	} else if f != "" {
		b, err = os.ReadFile(f)
	} else {
		err = errors.New("用法：maze apply -f <文件>")
	}
	if err != nil {
		return err
	}
	objs, err := loadObjects(b)
	if err != nil {
		return err
	}
	rt, _, err := runtime.Load(s)
	if err != nil {
		return err
	}
	before := map[string]*spec.App{}
	for _, o := range objs {
		if app, ok := o.Spec.(*spec.App); ok {
			if _, err := rt.Check(app); err != nil {
				return fmt.Errorf("App/%s：%w", o.Metadata.Name, err)
			}
			if old, err := s.App(o.Metadata.Name); err == nil {
				before[o.Metadata.Name] = old
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		notes, err := s.Apply(o, a.has("--adopt"))
		if err != nil {
			return err
		}
		say("已保存 %s/%s", o.Kind, o.Metadata.Name)
		for _, n := range notes {
			say("  注意：%s", n)
		}
	}
	for _, o := range objs { // 全部保存之后再提醒：连接的对方可能写在后面
		if app, ok := o.Spec.(*spec.App); ok {
			notes, err := rt.Check(app)
			if err != nil {
				return err
			}
			for _, n := range notes {
				say("注意：%s：%s", o.Metadata.Name, n)
			}
			if err := needsRestart(rt, o.Metadata.Name, before[o.Metadata.Name], app); err != nil {
				return err
			}
		}
	}
	return syncNetwork(rt)
}

// needsRestart 提醒用户：在前台运行的应用，端口在启动时就固定了，新增的要重启才有。
func needsRestart(rt runtime.Runtime, name string, old, app *spec.App) error {
	k, ok := rt.(*runtime.K3s)
	if !ok || old == nil {
		return nil
	}
	on, err := k.Running(name)
	if err != nil || !on {
		return err
	}
	if service, err := k.Service(name); err != nil {
		return err
	} else if service { // 由控制器重启
		if !reflect.DeepEqual(old, app) {
			say("%s 正在后台运行，会按新的声明自动重启", name)
		}
		return nil
	}
	if slices.ContainsFunc(app.Listen, func(p int) bool { return !slices.Contains(old.Listen, p) }) ||
		slices.ContainsFunc(app.Connect, func(c spec.Connect) bool { return !slices.Contains(old.Connect, c) }) {
		say("注意：%s 正在运行，重启后才能使用新增的 listen 和 connect", name)
	}
	return nil
}

// syncNetwork 让新的声明对正在运行的应用也生效。
func syncNetwork(rt runtime.Runtime) error {
	if err := rt.Sync(); err != nil {
		return fmt.Errorf("声明已保存，但网络权限还是旧的，请重试：%w", err)
	}
	return nil
}

func cmdRun(s *store.Store, a *args, unlock func()) (int, error) {
	app, err := known(s, a)
	if err != nil {
		return 1, err
	}
	un, err := exclusive(s, app)
	if err != nil {
		return 1, err
	}
	un = sync.OnceFunc(un)
	defer un()
	rt, _, err := runtime.Load(s)
	if err != nil {
		return 1, err
	}
	tty := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	run, err := rt.Start(app, a.rest, tty, un)
	if err != nil {
		return 1, err
	}
	unlock()
	start := time.Now()
	code, err := run()
	if err != nil {
		return 1, err
	}
	un()
	again, err := s.LockApp(app)
	if err != nil { // 别的命令已经在用它了，下面的提示就不可靠了
		return code, nil
	}
	defer again()
	// 提示写到 stderr，不混进应用的输出
	stray, err := life.Strays(s, app, start)
	if err != nil {
		return code, err
	}
	if len(stray) > 0 {
		slices.Sort(stray)
		fmt.Fprintf(os.Stderr, "\n注意：%s 把这些文件存在了自己的私有空间，不在你真正的目录里：\n", app)
		for _, p := range stray[:min(10, len(stray))] {
			fmt.Fprintf(os.Stderr, "  ~/%s\n", fsx.Show(p))
		}
		if n := len(stray) - 10; n > 0 {
			fmt.Fprintf(os.Stderr, "  ……还有 %d 个\n", n)
		}
		fmt.Fprintf(os.Stderr, "可以到 %s/state 里取\n", s.AppDir(app))
	}
	return code, remindPending(s, app)
}

// remindPending 提示还没提交的改动。
func remindPending(s *store.Store, app string) error {
	ps, err := life.Pending(s, app)
	for _, p := range ps {
		if p.Err == nil {
			fmt.Fprintf(os.Stderr, "\n%s 对 %s 有 %d 处未提交的改动：maze diff %s\n", app, p.Layer.Dir, len(p.Changes), app)
		}
	}
	return err
}

func cmdDiff(s *store.Store, a *args) error {
	app, err := a.arg(1, "应用")
	if err != nil {
		return err
	}
	ps, err := life.Pending(s, app)
	if err != nil {
		return err
	}
	if len(ps) == 0 {
		say("没有未提交的改动")
	}
	for _, p := range ps {
		say("== HomeDir/%s %s", p.Layer.Dir, p.Layer.Sub)
		if p.Err != nil {
			say("无法比较：%v。应用的版本在 %s", p.Err, p.Layer.Upper())
			continue
		}
		lower, err := p.Layer.Lower(s)
		if err != nil {
			return err
		}
		for _, c := range p.Changes {
			say("%s", c)
			if c.IsWrite() && c.Target == "" {
				printDiff(lower, string(c.Rel), p.Layer.Upper(), string(c.Rel))
			}
		}
	}
	return nil
}

func layers(s *store.Store, app, dir string) ([]*layer.Layer, error) {
	ls, err := layer.All(s, app)
	return slices.DeleteFunc(ls, func(l *layer.Layer) bool { return dir != "" && l.Dir != dir }), err
}

func cmdSubmit(s *store.Store, a *args) error {
	app, err := a.arg(1, "应用")
	if err != nil {
		return err
	}
	spec, err := s.App(app)
	if err != nil {
		return err
	}
	un, err := exclusive(s, app)
	if err != nil {
		return err
	}
	defer un()
	ls, err := layers(s, app, "")
	if err != nil {
		return err
	}
	n := 0
	for _, l := range ls {
		if !slices.ContainsFunc(spec.Mounts, func(m mount) bool { return m.Dir == l.Dir && m.SubPath == l.Sub && m.Mode == "propose" }) {
			continue // cow 的改动只留在本应用
		}
		r, err := merge.Submit(s, app, l)
		if err != nil {
			return err
		}
		if r == nil {
			continue
		}
		n++
		say("提交 %s：%s，%d 处改动", r.ID, r.Dir, len(r.Items))
		if len(r.Reasons) > 0 {
			say("需要确认：\n  %s\n查看：maze review %s", strings.Join(r.Reasons, "\n  "), r.ID)
			continue
		}
		if err := doMerge(s, r, merge.None); err != nil {
			return err
		}
	}
	if n == 0 {
		say("没有可以提交的改动")
	}
	return nil
}

func doMerge(s *store.Store, r *merge.Request, take merge.Take) error {
	_, err := merge.Merge(s, r, take)
	var c *merge.ConflictError
	if errors.As(err, &c) && take == merge.None {
		return fmt.Errorf("%w\n用 maze review %s --approve --take app|mine|both 选择保留哪一份", err, r.ID)
	}
	if err == nil {
		say("已合并 %s。撤销：maze undo %s", r.ID, r.ID)
	}
	return err
}

func cmdDiscard(s *store.Store, a *args) error {
	app, err := a.arg(1, "应用")
	if err != nil {
		return err
	}
	dir, err := a.arg(2, "目录")
	if err != nil {
		return err
	}
	un, err := exclusive(s, app)
	if err != nil {
		return err
	}
	defer un()
	ls, err := layers(s, app, dir)
	if err != nil {
		return err
	}
	for _, l := range ls {
		if r, err := merge.Pending(s, app, l); err != nil {
			return err
		} else if r != nil {
			return fmt.Errorf("提交 %s 还没处理，先用 maze review %s 合并或拒绝它", r.ID, r.ID)
		}
	}
	e, err := life.Discard(s, app, ls)
	if err != nil {
		return err
	}
	if e == nil {
		say("没有改动可以放弃")
	} else {
		say("已移到回收站：%s", places(e))
	}
	return nil
}

func cmdReview(s *store.Store, a *args) error {
	if len(a.pos) < 2 {
		rs, err := merge.List(s)
		if len(rs) == 0 && err == nil {
			say("没有等待处理的提交")
		}
		for _, r := range rs {
			say("%s  %s → %s  %d 处改动  %s", r.ID, r.App, r.Dir, len(r.Items), store.When(r.Created))
		}
		return err
	}
	r, err := merge.Get(s, a.pos[1])
	if err != nil {
		return err
	}
	switch {
	case a.has("--approve") && a.has("--reject"):
		return errors.New("--approve 和 --reject 只能选一个")
	case a.has("--reject"):
		if err := merge.Reject(s, r); err != nil {
			return err
		}
		say("已拒绝。改动仍在 %s 里，可以用 maze discard 放弃", r.App)
		return nil
	case a.has("--approve"):
		un, err := exclusive(s, r.App)
		if err != nil {
			return err
		}
		defer un()
		return doMerge(s, r, merge.Take(a.flags["--take"]))
	}
	root, err := s.HomeDirPath(r.Dir)
	if err != nil {
		return err
	}
	say("提交 %s：%s（%s）→ %s", r.ID, r.App, r.Source, r.Dir)
	for _, why := range r.Reasons {
		say("  需要确认：%s", why)
	}
	for n, it := range r.Items {
		c := it.Change
		c.Rel = it.Path
		say("\n%s", &c)
		st, err := merge.Evaluate(root, it)
		if err != nil {
			return err
		}
		if st.Conflict != "" {
			say("  冲突：%s", st.Conflict)
		}
		if it.IsWrite() && it.Target == "" {
			dir := r.Payload(n)
			i := strings.LastIndexByte(dir, '/')
			printDiff(root, string(it.Path), dir[:i], dir[i+1:])
		}
	}
	say("\n合并：maze review %s --approve    拒绝：maze review %s --reject", r.ID, r.ID)
	return nil
}

func cmdUndo(s *store.Store, a *args) error {
	if len(a.pos) < 2 {
		js, err := merge.Journals(s)
		names := map[string]string{"done": "可撤销", "undone": "已撤销", "interrupted": "曾被中断"}
		for _, j := range js {
			say("%s  %s → %s  %d 步  %s  %s", j.ID, j.App, j.Dir, len(j.Steps), store.When(j.Time), names[j.Status])
		}
		return err
	}
	j, changed, err := merge.Undo(s, a.pos[1], a.has("--skip-changed"))
	if err != nil {
		return err
	}
	say("已撤销 %s", j.ID)
	for _, c := range changed {
		say("  跳过（后来又被改过）：%s", c)
	}
	return nil
}

func cmdRm(s *store.Store, a *args) error {
	app, err := a.arg(1, "应用")
	if err != nil {
		return err
	}
	un, err := exclusive(s, app)
	if err != nil {
		return err
	}
	defer un()
	meta, err := s.Meta(app)
	if err != nil {
		return err
	}
	if meta != nil {
		n, size, err := life.Size(s.AppDir(app) + "/state")
		if err != nil {
			return err
		}
		_, cache, err := life.Size(s.AppDir(app) + "/cache")
		if err != nil {
			return err
		}
		say("缓存          %s", human(cache))
		say("配置和数据    %s，%d 个文件，最后使用 %s", human(size), n, store.When(meta.LastRun))
		ps, err := life.Pending(s, app)
		if err != nil {
			return err
		}
		for _, p := range ps {
			say("未提交的改动  %s：%d 处", p.Layer.Dir, len(p.Changes))
		}
	}
	where, picked := "", 0
	for f, w := range map[string]string{"--keep": "", "--archive": life.Attic, "--discard": life.Trash} {
		if a.has(f) {
			where = w
			picked++
		}
	}
	if picked > 1 {
		return errors.New("--keep、--archive、--discard 只能选一个")
	}
	if picked == 0 && meta != nil && term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Print("配置和数据怎么处理？[k 保留（默认）/ a 归档 / d 丢弃 / q 取消] ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		switch strings.TrimSpace(line) {
		case "", "k":
		case "a":
			where = life.Attic
		case "d":
			where = life.Trash
		default:
			return errors.New("已取消，什么都没有改")
		}
	}
	e, err := life.Remove(s, app, where)
	if err != nil {
		return err
	}
	switch {
	case e != nil:
		say("已卸载 %s，数据移到 %s", app, places(e))
	case meta != nil:
		say("已卸载 %s，数据保留", app)
	default:
		say("已卸载 %s", app)
	}
	rt, _, err := runtime.Load(s)
	if err != nil {
		return err
	}
	return syncNetwork(rt)
}

// places 列出一个条目的全部位置：别的分区上的改动归档在那个分区。
// 主目录分区上如果只有 manifest.json，就不用列。
func places(e *life.Entry) string {
	var out []string
	if n, _, _ := life.Size(e.Path); n > 1 || len(e.Others) == 0 {
		out = append(out, e.Path)
	}
	for _, p := range e.Others {
		out = append(out, p.Dir)
	}
	return strings.Join(out, " 和 ")
}

func human(n int64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	}
	if n >= 1<<20 {
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	if n >= 1<<10 {
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d 字节", n)
}

func cmdState(s *store.Store, a *args) error {
	apps, err := s.AppsWithData()
	if err != nil {
		return err
	}
	for _, app := range apps {
		m, err := s.Meta(app)
		if err != nil {
			return err
		}
		n, size, err := life.Size(s.AppDir(app) + "/state")
		if err != nil {
			return err
		}
		phase := map[string]string{"Active": "使用中", "Idle": "闲置"}[m.Phase]
		say("%-20s %s  %8s  %5d 个文件  最后使用 %s  来自 %s", app, phase, human(size), n, store.When(m.LastRun), m.Source)
	}
	return nil
}

func cmdEntries(s *store.Store, a *args) error {
	where := a.pos[0]
	if len(a.pos) < 2 {
		es, err := life.Entries(s, where)
		for _, e := range es {
			say("%s  %-20s %8s  %5d 个文件  来自 %s  （%s）", e.ID(), e.App, human(e.Size), e.Files, e.Meta.Source, e.Reason)
		}
		return err
	}
	id, err := a.arg(2, "编号")
	if err != nil {
		return err
	}
	e, err := life.Find(s, where, id)
	if err != nil {
		return err
	}
	switch {
	case a.pos[1] == "restore":
		un, err := exclusive(s, e.App)
		if err != nil {
			return err
		}
		defer un()
		if err := life.Unpack(s, e); err != nil {
			return err
		}
		say("已恢复 %s 的数据。重新 apply 这个应用就能继续使用", e.App)
	case a.pos[1] == "discard" && where == life.Attic:
		if err := life.ToTrash(s, e); err != nil {
			return err
		}
		say("已移到回收站")
	default:
		return fmt.Errorf("不认识的操作 %s", a.pos[1])
	}
	return nil
}

func cmdSearch(s *store.Store, a *args) error {
	w, err := a.arg(1, "要搜索的词")
	if err != nil {
		return err
	}
	hits, skipped, err := life.Search(s, w)
	for _, h := range hits {
		say("%s  %s  %s（%s）", h.Where, h.App, fsx.Show(h.Path), h.By)
	}
	if skipped > 0 {
		say("另有 %d 个超过 20 MB 的文件只比对了文件名", skipped)
	}
	return err
}

func cmdGC(s *store.Store, a *args) error {
	acts, err := life.Due(s)
	if err != nil {
		return err
	}
	if len(acts) == 0 {
		say("没有到期的内容")
	}
	for _, x := range acts {
		if a.has("--apply") {
			if err := x.Do(); err != nil {
				return err
			}
		}
		say("%s  %s（%s）", x.Verb, x.What, x.Why)
	}
	if len(acts) > 0 && !a.has("--apply") {
		say("以上只是预览，加 --apply 才会执行")
	}
	return nil
}
