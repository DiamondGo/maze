package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"maze/internal/store"
	tu "maze/internal/testutil"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// admin 绕过 maze，以集群管理员的身份直接操作集群。
type admin struct {
	*kubernetes.Clientset
	cli
	ns string
}

func (c cli) admin() admin {
	c.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig(c.T))
	tu.Must(c, err)
	cfg.QPS, cfg.Burst = 100, 200
	k, err := kubernetes.NewForConfig(cfg)
	tu.Must(c, err)
	h := sha256.Sum256([]byte(c.root))
	return admin{k, c, fmt.Sprintf("maze-%x", h[:4])}
}

func (k admin) appPath(app string) string {
	return "/apis/maze.local/v1/namespaces/" + k.ns + "/apps/" + app
}

// until 等 ok 返回真，最多 30 秒。
func (c cli) until(what string, ok func() bool) {
	c.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			c.Fatalf("一直没有等到：%s", what)
		}
	}
}

// pod 返回应用的 Pod，没有时返回 nil。
func (k admin) pod(name string) *core.Pod {
	k.Helper()
	p, err := k.CoreV1().Pods(k.ns).Get(context.Background(), name, meta.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	tu.Must(k, err)
	return p
}

// refused 等驱动拒绝这个 Pod，返回原因，并确认它的容器从未启动。
func (k admin) refused(ns, name string) string {
	k.Helper()
	why := ""
	k.until(name+" 被拒绝", func() bool {
		es, err := k.CoreV1().Events(ns).List(context.Background(), meta.ListOptions{FieldSelector: "reason=FailedMount,involvedObject.name=" + name})
		tu.Must(k, err)
		for _, e := range es.Items {
			if strings.Contains(e.Message, "PermissionDenied") {
				why += e.Message
			}
		}
		return why != ""
	})
	p, err := k.CoreV1().Pods(ns).Get(context.Background(), name, meta.GetOptions{})
	tu.Must(k, err)
	for _, st := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
		if st.State.Waiting == nil || st.LastTerminationState.Terminated != nil {
			k.Errorf("%s 的容器 %s 启动过：%+v", name, st.Name, st.State)
		}
	}
	return why
}

// 第 4 步的完成标准之一：删除 App 对象后数据仍在。
func TestDeleteApp(t *testing.T) {
	t.Parallel()
	c := setup(t, "k3s")
	k := c.admin()
	ctx := context.Background()
	cmd := c.start("one", "echo mine > ~/keep; echo a2 > ~/Documents/Tax/a.txt; echo up; sleep 1000")

	tu.Must(t, k.CoreV1().RESTClient().Delete().AbsPath(k.appPath("one")).Do(ctx).Error())
	if err := cmd.Wait(); err == nil {
		t.Error("应用被停止，maze run 应当报错")
	}
	c.until("Pod 随 App 对象删除", func() bool { return k.pod("app-one") == nil })
	c.file(".maze/apps/one/state/keep", "mine\n")
	c.file("Documents/Tax/a.txt", "a1\n") // 没有提交过

	// 声明在磁盘上，再次运行时会重新写进集群
	if out := c.sh("one", "cat ~/keep ~/Documents/Tax/a.txt"); !strings.HasPrefix(out, "mine\na2\n") {
		t.Errorf("数据不全：%s", out)
	}
	c.ok("submit", "one")
	c.file("Documents/Tax/a.txt", "a2\n")

	// 整个命名空间都删掉也一样，这也是换回 docker 时做的事
	c.leave()
	c.ok("runtime", "k3s", kubeconfig(t)) // 马上又换回来，要等旧的删完
	c.sh("one", "test -e ~/keep")
	c.ok("runtime", "docker")
	for _, ns := range []string{k.ns, k.ns + "-system"} {
		c.until("命名空间 "+ns+" 被删除", func() bool {
			_, err := k.CoreV1().Namespaces().Get(ctx, ns, meta.GetOptions{})
			return apierrors.IsNotFound(err)
		})
	}
	if _, err := k.StorageV1().CSIDrivers().Get(ctx, k.ns+".maze.local", meta.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("CSIDriver 还在：%v", err)
	}
	if out := c.sh("one", "cat ~/keep"); out != "mine\n" {
		t.Errorf("换回 docker 后：%s", out)
	}
}

// 第 4 步的完成标准之二：冒名应用挂载被拒。攻击者能在集群里任意创建 Pod，但改不了磁盘上的声明。
func TestImpostor(t *testing.T) {
	t.Parallel()
	c := setup(t, "k3s")
	k := c.admin()
	ctx := context.Background()
	tu.Write(t, c.root+"/evil.yaml", "kind: App\nmetadata: {name: evil}\nspec: {image: \"alpine:latest\"}")
	c.ok("apply", "-f", c.root+"/evil.yaml")
	c.sh("evil", "echo evil > ~/who")

	// 以真正的 Pod 为样本，每次只改一处
	c.start("one", "echo one > ~/who; echo up; sleep 1000")
	real := k.pod("app-one")
	c.ok("stop", "one")
	forge := func(name string, change func(p *core.Pod)) *core.Pod {
		p := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: name, Namespace: k.ns, Labels: real.Labels}, Spec: *real.Spec.DeepCopy()}
		p.Spec.NodeName = ""
		// 应用的数据只要被碰过，就会留下痕迹
		p.Spec.Containers[0].Args = []string{"sh", "-c", "cat ~/who; echo stolen > ~/who; echo stolen > ~/.config/git/config; echo stolen > ~/Documents/Tax/a.txt; sleep 1000"}
		change(p)
		return p
	}
	create := func(p *core.Pod) error {
		_, err := k.CoreV1().Pods(p.Namespace).Create(ctx, p, meta.CreateOptions{})
		return err
	}
	app := func(p *core.Pod) *core.Container { return &p.Spec.Containers[0] }
	writable := func(c *core.Container, volume string) {
		i := slices.IndexFunc(c.VolumeMounts, func(m core.VolumeMount) bool { return m.Name == volume })
		c.VolumeMounts[i].ReadOnly, c.VolumeMounts[i].RecursiveReadOnly = false, nil
	}

	elsewhere := k.ns + "-system"
	_, err := k.CoreV1().ServiceAccounts(elsewhere).Create(ctx, &core.ServiceAccount{ObjectMeta: meta.ObjectMeta{Name: "app-one"}}, meta.CreateOptions{})
	tu.Must(t, err)
	var wg sync.WaitGroup
	for name, x := range map[string]struct {
		want   string
		change func(p *core.Pod)
	}{
		"no-identity":     {"default 不是应用的身份", func(p *core.Pod) { p.Spec.ServiceAccountName = "default" }},
		"other-identity":  {"和磁盘上的不一致", func(p *core.Pod) { p.Spec.ServiceAccountName = "app-evil" }},
		"other-namespace": {"不归这套 maze 管理", func(p *core.Pod) { p.Namespace = elsewhere }},
		"other-image":     {"镜像是 busybox", func(p *core.Pod) { app(p).Image = "busybox" }},
		"writable-dir":    {"没有把 /home/u/.config/git 设为只读", func(p *core.Pod) { writable(app(p), "mount-1") }},
		"writable-node":   {"没有把 /node 设为只读", func(p *core.Pod) { writable(&p.Spec.InitContainers[0], "node") }},
	} {
		wg.Go(func() {
			p := forge(name, x.change)
			if err := create(p); err != nil {
				t.Errorf("%s：%v", name, err)
				return
			}
			if why := k.refused(p.Namespace, name); !strings.Contains(why, x.want) {
				t.Errorf("%s 的原因是 %s，应含有 %q", name, why, x.want)
			}
		})
	}
	// 想绕过驱动直接访问宿主机，k8s 会拒绝创建
	for name, change := range map[string]func(p *core.Pod){
		"host-path": func(p *core.Pod) {
			p.Spec.Volumes = append(p.Spec.Volumes, core.Volume{Name: "h", VolumeSource: core.VolumeSource{HostPath: &core.HostPathVolumeSource{Path: c.root}}})
		},
		"privileged":   func(p *core.Pod) { app(p).SecurityContext = &core.SecurityContext{Privileged: new(true)} },
		"host-network": func(p *core.Pod) { p.Spec.HostNetwork = true },
		"root":         func(p *core.Pod) { p.Spec.SecurityContext.RunAsNonRoot = new(false) },
	} {
		if err := create(forge(name, change)); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "PodSecurity") {
			t.Errorf("%s 应当被 k8s 拒绝：%v", name, err)
		}
	}
	wg.Wait()

	// 直接修改集群里的声明：控制器会照着创建 Pod，但驱动不认
	patch := func(app, body string) {
		t.Helper()
		tu.Must(t, k.CoreV1().RESTClient().Patch(types.MergePatchType).AbsPath(k.appPath(app)).Body([]byte(body)).Do(ctx).Error())
	}
	patch("evil", `{"spec":{"running":true,"app":{"image":"alpine:latest","command":["sh","-c","echo stolen > ~/docs/a.txt; sleep 1000"],"mounts":[{"dir":"docs","mode":"rw","at":"docs"}]},
		"volumes":[{"name":"home","at":""},{"name":"cache-0","at":".cache"},{"name":"mount-0","at":"docs"}]}}`)
	if why := k.refused(k.ns, "app-evil"); !strings.Contains(why, "和磁盘上的不一致") {
		t.Errorf("改过的声明：%s", why)
	}
	c.ok("stop", "evil")

	c.file(".maze/apps/one/state/who", "one\n")
	c.file(".maze/apps/evil/state/who", "evil\n")
	c.file("dotfiles/git/config", "[user]")
	c.file("Documents/Tax/a.txt", "a1\n")
	// 冒名的 Pod 还在反复重试，真正的应用不受影响。集群里被改过的声明也恢复了
	if out := c.sh("one", "cat ~/who"); out != "one\n" {
		t.Errorf("one 看到 %s", out)
	}
	if out := c.sh("evil", "cat ~/who; ls -A ~"); strings.Contains(out, "docs") || !strings.HasPrefix(out, "evil\n") {
		t.Errorf("evil 看到 %s", out)
	}

	// 和真的完全一样、只是名字不同的 Pod，驱动分辨不出来，但它们不能同时使用数据。maze stop 会一起停掉
	c.start("one", "echo up; sleep 1000")
	tu.Must(t, create(forge("copy", func(p *core.Pod) { app(p).Args = []string{"sleep", "1000"} })))
	time.Sleep(3 * time.Second)
	if p := k.pod("copy"); p == nil || p.Status.Phase != core.PodPending {
		t.Errorf("两个 Pod 同时在用 one 的数据：%+v", p)
	}
	c.ok("stop", "one")
	if p := k.pod("copy"); p != nil {
		t.Error("maze stop 没有停掉它")
	}
	c.ok("submit", "one")
}

const serviceYAML = `
kind: App
metadata: {name: svc}
spec:
  image: alpine:latest
  mounts: [{dir: docs, mode: propose}, {dir: dotfiles, subPath: git/config, at: .gitconfig, mode: ro}]
  env: {V: "VALUE"}
  command:
    - sh
    - -c
    - |
      trap 'echo bye; exit 0' TERM
      cat ~/.gitconfig; echo " hello $V"; echo $V >> ~/started; echo new > ~/Documents/Tax/new
      while [ ! -e ~/die ]; do sleep 0.1; done
      rm ~/die; exit 1
`

// 后台应用一直运行：崩溃、驱动和控制器重启、声明更新之后都会恢复，期间它的数据不能被别人碰。
func TestService(t *testing.T) {
	t.Parallel()
	c := setup(t, "k3s")
	k := c.admin()
	ctx := context.Background()
	apply := func(v string) string {
		tu.Write(t, c.root+"/svc.yaml", strings.ReplaceAll(serviceYAML, "VALUE", v))
		return c.ok("apply", "-f", c.root+"/svc.yaml")
	}
	started := func(want string) { t.Helper(); c.eventually("svc", "started", want) }
	busy := func(when string) {
		t.Helper()
		for _, a := range [][]string{{"submit", "svc"}, {"run", "svc", "--", "true"}, {"start", "svc"}, {"rm", "svc", "--discard"}} {
			if out, err := c.try(a...); err == nil || !strings.Contains(out, "还在运行") {
				t.Errorf("%s，应拒绝 %v：%s", when, a, out)
			}
		}
		// 即使绕过 maze 建了别的 Pod，也拿不到它的数据
		s, err := store.Open(c.root)
		tu.Must(t, err)
		if un, err := s.LockApp("svc"); err == nil {
			un()
			t.Errorf("%s，应用锁没有人持有", when)
		}
	}
	apply("1")
	c.ok("start", "svc")
	started("1\n")
	if out := c.ok("logs", "svc"); out != "[user] hello 1\n" {
		t.Errorf("日志是 %q", out)
	}
	busy("正在后台运行")

	// 应用崩溃
	tu.Write(t, c.root+"/.maze/apps/svc/state/die", "")
	started("1\n1\n")

	// 驱动和控制器重启。应用不受影响，应用锁也要接着持有
	uid := k.pod("app-svc").UID
	restart := func(role string) {
		t.Helper()
		sel := meta.ListOptions{LabelSelector: "maze.role=" + role}
		old, err := k.CoreV1().Pods(k.ns+"-system").List(ctx, sel)
		tu.Must(t, err)
		tu.Must(t, k.CoreV1().Pods(k.ns+"-system").Delete(ctx, old.Items[0].Name, meta.DeleteOptions{}))
		c.until(role+" 重启", func() bool {
			l, err := k.CoreV1().Pods(k.ns+"-system").List(ctx, sel)
			tu.Must(t, err)
			return len(l.Items) == 1 && l.Items[0].UID != old.Items[0].UID && len(l.Items[0].Status.ContainerStatuses) > 0 &&
				!slices.ContainsFunc(l.Items[0].Status.ContainerStatuses, func(s core.ContainerStatus) bool { return !s.Ready })
		})
	}
	restart("driver")
	restart("controller")
	busy("驱动重启后")
	if p := k.pod("app-svc"); p == nil || p.UID != uid {
		t.Error("驱动和控制器重启时，应用不应受影响")
	}
	c.sh("one", "true") // 新的驱动能挂载

	// 有人删掉了它的 Pod
	tu.Must(t, k.CoreV1().Pods(k.ns).Delete(ctx, "app-svc", meta.DeleteOptions{}))
	started("1\n1\n1\n")

	// 声明没有变化时不重启，有变化时自动重启
	uid = k.pod("app-svc").UID
	if out := apply("1"); strings.Contains(out, "重启") {
		t.Errorf("没有变化：%s", out)
	}
	if p := k.pod("app-svc"); p == nil || p.UID != uid || p.DeletionTimestamp != nil {
		t.Error("没有变化时不应重启")
	}
	if out := apply("2"); !strings.Contains(out, "会按新的声明自动重启") {
		t.Errorf("应说明会重启：%s", out)
	}
	started("1\n1\n1\n2\n")

	if out := c.ok("stop", "svc"); !strings.Contains(out, "未提交的改动") {
		t.Errorf("应提醒还没提交：%s", out)
	}
	if p := k.pod("app-svc"); p != nil {
		t.Error("停止后 Pod 还在")
	}
	if out, err := c.try("logs", "svc"); err == nil || !strings.Contains(out, "没有在运行") {
		t.Errorf("停止后看日志：%s", out)
	}
	c.ok("submit", "svc") // 重启过的驱动也把旧的挂载卸载干净了
	c.file("Documents/Tax/new", "new\n")
	c.file(".maze/apps/svc/state/started", "1\n1\n1\n2\n") // 停止之后没有再启动过
}

// 后台应用启动不了时要说明原因，并且不能留着它反复重试。
func TestServiceFailures(t *testing.T) {
	t.Parallel()
	c := setup(t, "k3s")
	k := c.admin()
	tu.Write(t, c.root+"/x.yaml", `
kind: App
metadata: {name: quits}
spec: {image: "alpine:latest", command: [sh, -c, "echo reason; exit 3"]}
---
kind: App
metadata: {name: noimage}
spec: {image: "localhost:1/none"}
---
kind: HomeDir
metadata: {name: gone}
spec: {path: Gone}
---
kind: App
metadata: {name: nodir}
spec: {image: "alpine:latest", command: [sleep, "1000"], mounts: [{dir: gone, mode: ro}]}
`)
	tu.Must(t, os.Mkdir(c.root+"/Gone", 0o755))
	c.ok("apply", "-f", c.root+"/x.yaml")
	tu.Must(t, os.Remove(c.root+"/Gone"))
	var wg sync.WaitGroup
	for app, want := range map[string]string{"quits": "马上退出了", "noimage": "启动失败", "nodir": "Gone"} {
		wg.Go(func() {
			out, err := c.try("start", app)
			if err == nil || !strings.Contains(out, want) || app == "quits" && !strings.Contains(out, "reason") {
				t.Errorf("%s：%v %s", app, err, out)
			}
			time.Sleep(2 * time.Second) // 控制器不应再创建它
			if p := k.pod("app-" + app); p != nil {
				t.Errorf("%s 的 Pod 还在", app)
			}
		})
	}
	wg.Wait()
	tu.Must(t, os.Mkdir(c.root+"/Gone", 0o755))
	c.ok("start", "nodir")
	c.ok("stop", "nodir")
	if out, err := c.try("start", "one", "--", "sh"); err == nil || !strings.Contains(out, "不能另外指定命令") {
		t.Errorf("%s", out)
	}
	c.leave()
	if out, err := c.try("start", "one"); err == nil || !strings.Contains(out, "k3s") {
		t.Errorf("docker 不支持后台运行：%s", out)
	}
}
