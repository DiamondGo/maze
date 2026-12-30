package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	tu "maze/internal/testutil"

	netv1 "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const netYAML = `
kind: App
metadata: {name: db}
spec: {image: "alpine:latest", listen: [5432]}
---
kind: App
metadata: {name: web}
spec: {image: "alpine:latest", connect: [{app: db, port: 5432}]}
---
kind: App
metadata: {name: evil1}
spec: {image: "alpine:latest"}
---
kind: App
metadata: {name: evil2}
spec: {image: "alpine:latest"}
---
kind: App
metadata: {name: evil3}
spec: {image: "alpine:latest", listen: [5432]}
---
kind: App
metadata: {name: net}
spec: {image: "alpine:latest", internet: any}
`

// probe 定义 t 名字 地址 端口：输出 名字=open 或 名字=blocked。
const probe = `t() { if nc -w1 $2 $3 </dev/null >/dev/null 2>&1; then echo $1=open; else echo $1=blocked; fi; }; `

func wantNet(t *testing.T, who, out string, open ...string) {
	t.Helper()
	n := 0
	for _, l := range strings.Fields(out) { // 只认 名字=open 和 名字=blocked
		name, state, ok := strings.Cut(l, "=")
		if !ok || (state != "open" && state != "blocked") {
			continue
		}
		n++
		want := "blocked"
		for _, o := range open {
			if o == name {
				want = "open"
			}
		}
		if state != want {
			t.Errorf("%s → %s 是 %s，应为 %s", who, name, state, want)
		}
	}
	if n < 9 {
		t.Errorf("%s 的结果不全：%s", who, out)
	}
}

// 第 2 步的完成标准：未声明的应用间访问和外网访问均失败。从应用的第一条指令起就要成立。
func TestNetwork(t *testing.T) {
	t.Parallel()
	c := setup(t, "k3s")
	tu.Write(t, c.root+"/net.yaml", netYAML)
	c.ok("apply", "-f", c.root+"/net.yaml")
	// 6000 端口在监听但没有声明
	c.start("db", "hostname -i > ~/ip; nc -lk -p 5432 -e echo ok & nc -lk -p 6000 -e echo ok & sleep 1; echo up; wait")
	// 应用自己打开的端口谁都不能直接连，声明过的也要经过转发器（61000）
	b, err := os.ReadFile(c.root + "/.maze/apps/db/state/ip")
	tu.Must(t, err)
	db := strings.TrimSpace(string(b))
	node := db[:strings.LastIndexByte(db, '.')] + ".1" // 节点自己，kubelet 监听着 10250
	all := probe + "t db-direct " + db + " 5432 & t db-undeclared " + db + " 6000 & t db-forward " + db + " 61000 & t localhost 127.0.0.1 5432 & t api $KUBERNETES_SERVICE_HOST 443 & t node " + node +
		" 10250 & t internet 1.1.1.1 443 & t dns 8.8.8.8 53 & t db-by-name db 5432 & wait; env; ls /var/run/secrets/kubernetes.io 2>&1; true"

	want := map[string][]string{"evil1": nil, "evil2": nil, "evil3": nil, "web": {"db-forward", "db-by-name", "localhost"}, "net": {"internet", "dns"}}
	var wg sync.WaitGroup
	for app, open := range want {
		wg.Go(func() {
			out, err := c.try("run", app, "--", "sh", "-c", all)
			if err != nil {
				t.Errorf("%s：%v %s", app, err, out)
			}
			wantNet(t, app, out, open...)
			if app != "web" && strings.Contains(out, "DB_") || strings.Contains(out, "serviceaccount") {
				t.Errorf("%s 看到了不该看到的信息：%s", app, out)
			}
		})
	}
	wg.Wait()
	if out := c.sh("net", "nslookup example.com 2>&1 | tail -3"); !strings.Contains(out, "Address") {
		t.Errorf("internet: any 应能解析域名：%s", out)
	}

	// 撤销声明后，正在运行的应用也立刻失去权限
	c.start("web", `get() { echo "$(nc -w2 db 5432 </dev/null 2>/dev/null) $(nc -w2 127.0.0.1 5432 </dev/null 2>/dev/null)"; }
		get > ~/first; echo up; while :; do get > ~/now.tmp; mv ~/now.tmp ~/now; sleep 0.2; done`)
	c.file(".maze/apps/web/state/first", "ok ok\n")
	tu.Write(t, c.root+"/web.yaml", "kind: App\nmetadata: {name: web}\nspec: {image: \"alpine:latest\"}")
	c.ok("apply", "-f", c.root+"/web.yaml")
	c.eventually("web", "now", " \n") // 两种方式都没有回答
}

// eventually 等应用把 want 写进它的 ~/name。
func (c cli) eventually(app, name, want string) {
	c.Helper()
	var b []byte
	for range 80 {
		if b, _ = os.ReadFile(c.root + "/.maze/apps/" + app + "/state/" + name); string(b) == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	c.Fatalf("%s 的 %s 是 %q，应为 %q", app, name, b, want)
}

// 第 3 步的完成标准：未修改的应用可以用 127.0.0.1 连到声明的服务。
// 服务端只监听 127.0.0.1，客户端也只认识 127.0.0.1。先启动客户端，这时服务端还没有安装。
func TestLocalhost(t *testing.T) {
	t.Parallel()
	c := setup(t, "k3s")
	tu.Write(t, c.root+"/web.yaml", `
kind: App
metadata: {name: web}
spec: {image: "alpine:latest", listen: [7000], connect: [{app: db, port: 80}, {app: db, port: 8080, as: 9090}]}`)
	tu.Write(t, c.root+"/db.yaml", `
kind: App
metadata: {name: db}
spec: {image: "alpine:latest", listen: [80, 8080], connect: [{app: web, port: 7000}]}`)
	if out := c.ok("apply", "-f", c.root+"/web.yaml"); !strings.Contains(out, "还没有应用 db") {
		t.Errorf("应提醒 db 还不存在：%s", out)
	}
	// 第一条命令就访问：转发器必须在应用之前就绪。没有服务时应当报错，而不是"成功但没有内容"
	c.start("web", `wget -T2 -O- http://127.0.0.1/ > ~/early 2>&1
		nc -lk -s 127.0.0.1 -p 7000 -e echo web & echo up
		while :; do echo "$(nc -w2 127.0.0.1 80 </dev/null 2>&1) $(nc -w2 localhost 9090 </dev/null 2>&1)" > ~/now.tmp; mv ~/now.tmp ~/now; sleep 0.2; done`)
	if b, err := os.ReadFile(c.root + "/.maze/apps/web/state/early"); err != nil || !strings.Contains(string(b), "reset by peer") {
		t.Errorf("服务没有启动时：%q %v", b, err)
	}
	c.ok("apply", "-f", c.root+"/db.yaml")
	for _, name := range []string{"first", "second"} { // 第二次是重启后的 db，它的地址变了，web 不用重启
		c.start("db", "nc -lk -s 127.0.0.1 -p 80 -e echo "+name+" & nc -lk -p 8080 -e echo other & nc -w2 127.0.0.1 7000 </dev/null > ~/web; echo up; wait")
		c.file(".maze/apps/db/state/web", "web\n") // 反方向同时也通
		c.eventually("web", "now", name+" other\n")
		c.ok("stop", "db") // 返回之后就能马上重新启动
		c.eventually("web", "now", " \n")
	}

	c.ok("stop", "web") // 它一直在访问同一个端口

	// 应用写完马上退出，对方读得慢：数据也要全部送到
	tu.Write(t, c.root+"/send.yaml", `
kind: App
metadata: {name: send}
spec: {image: "alpine:latest", connect: [{app: db, port: 80}]}`)
	c.ok("apply", "-f", c.root+"/send.yaml")
	c.start("db", "nc -lk -s 127.0.0.1 -p 80 -e sh -c 'read n; sleep 4; wc -c > ~/got-$n' & sleep 0.5; echo up; wait")
	// 这样的大小刚好能让应用早早写完，而大部分数据还堵在转发器里
	c.sh("send", `for n in 7 8 9 10; do nc 127.0.0.1 80 -e sh -c "echo $n; head -c ${n}000000 /dev/zero" & done; wait`)
	for _, n := range []string{"7", "8", "9", "10"} {
		c.eventually("db", "got-"+n, n+"000000\n")
	}

	// 运行中的应用新增端口要重启，撤销不用
	tu.Write(t, c.root+"/db2.yaml", `
kind: App
metadata: {name: db}
spec: {image: "alpine:latest", listen: [80, 8080, 81]}`) // 新增 81，去掉 connect
	if out := c.ok("apply", "-f", c.root+"/db2.yaml"); !strings.Contains(out, "重启后才能使用新增") {
		t.Errorf("应提醒重启：%s", out)
	}
	if out := c.ok("apply", "-f", c.root+"/db.yaml"); !strings.Contains(out, "重启后才能使用新增") {
		t.Errorf("新增 connect 也要提醒：%s", out)
	}
	if out := c.ok("apply", "-f", c.root+"/db.yaml"); strings.Contains(out, "重启") {
		t.Errorf("没有变化时不用提醒：%s", out)
	}
}

// 集群没有执行网络策略时，应用必须拒绝启动。这里用一条放行全部的策略来模拟。
func TestRefusesWithoutIsolation(t *testing.T) {
	t.Parallel()
	c := setup(t, "k3s")
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig(t))
	tu.Must(t, err)
	k, err := kubernetes.NewForConfig(cfg)
	tu.Must(t, err)
	h := sha256.Sum256([]byte(c.root))
	_, err = k.NetworkingV1().NetworkPolicies(fmt.Sprintf("maze-%x", h[:4])).Create(context.Background(), &netv1.NetworkPolicy{
		ObjectMeta: meta.ObjectMeta{Name: "allow-all"},
		Spec: netv1.NetworkPolicySpec{Egress: []netv1.NetworkPolicyEgressRule{{}}, Ingress: []netv1.NetworkPolicyIngressRule{{}},
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeEgress, netv1.PolicyTypeIngress}},
	}, meta.CreateOptions{})
	tu.Must(t, err)
	out, err := c.try("run", "one", "--", "touch", "/home/u/ran")
	if err == nil || !strings.Contains(out, "网络隔离没有生效") {
		t.Errorf("应该拒绝启动：%s", out)
	}
	if _, err := os.Stat(c.root + "/.maze/apps/one/state/ran"); err == nil {
		t.Error("应用不应运行过")
	}
}

// 没有 overlay 的应用用上用户命名空间：即使逃出容器，在宿主机上也没有任何用户的权限。
func TestUserNamespace(t *testing.T) {
	t.Parallel()
	c := setup(t, "k3s")
	tu.Write(t, c.root+"/ro.yaml", "kind: App\nmetadata: {name: ro}\nspec: {image: \"alpine:latest\", mounts: [{dir: dotfiles, mode: rw}]}")
	c.ok("apply", "-f", c.root+"/ro.yaml")
	out := c.sh("ro", "id -u; awk '{print $2}' /proc/self/uid_map; echo new > ~/dotfiles/git/new; ls -ln ~/dotfiles/git/config | awk '{print $3}'")
	f := strings.Fields(out)
	uid := fmt.Sprint(os.Getuid())
	if len(f) < 3 || f[0] != uid || f[1] == "0" || f[2] != uid {
		t.Errorf("得到 %q", out)
	}
	c.file("dotfiles/git/new", "new\n")
	if st, err := os.Stat(c.root + "/dotfiles/git/new"); err != nil || fmt.Sprint(tu.UID(st)) != uid {
		t.Errorf("写出的文件应属于当前用户：%v", err)
	}
}

// 错误要说清楚，并且不留下 Pod。
func TestStartFailures(t *testing.T) {
	t.Parallel()
	c := setup(t, "k3s")
	if out, err := c.try("run", "one", "--", "no-such-command"); err == nil || !strings.Contains(out, "no-such-command") {
		t.Errorf("命令不存在：%v %s", err, out)
	}
	tu.Write(t, c.root+"/bad.yaml", "kind: App\nmetadata: {name: bad}\nspec: {image: \"localhost:1/none\"}")
	c.ok("apply", "-f", c.root+"/bad.yaml")
	if out, err := c.try("run", "bad"); err == nil || !strings.Contains(out, "启动失败") {
		t.Errorf("镜像不存在：%v %s", err, out)
	}
	tu.Write(t, c.root+"/oom.yaml", "kind: App\nmetadata: {name: oom}\nspec: {image: \"alpine:latest\", limits: {memory: 20m}}")
	c.ok("apply", "-f", c.root+"/oom.yaml")
	if out, err := c.try("run", "oom", "--", "sh", "-c", "tail /dev/zero"); err == nil || !strings.Contains(out, "OOMKilled") {
		t.Errorf("内存超限：%v %s", err, out)
	}
	tu.Write(t, c.root+"/pids.yaml", "kind: App\nmetadata: {name: pids}\nspec: {image: a, limits: {pids: 10}}")
	if out, err := c.try("apply", "-f", c.root+"/pids.yaml"); err == nil {
		t.Errorf("不支持的限制应该拒绝，不能悄悄忽略：%s", out)
	}
	for _, app := range []string{"one", "bad", "oom"} {
		if out, err := c.try("diff", app); err != nil {
			t.Errorf("%s", out)
		}
		if out, err := c.try("discard", app, "docs"); err != nil { // 有残留的 Pod 时会报"还在运行"
			t.Errorf("%s 有残留：%s", app, out)
		}
	}
}
