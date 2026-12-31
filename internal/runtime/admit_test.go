package runtime

import (
	"errors"
	"strings"
	"testing"

	"maze/internal/nodeapi"
	"maze/internal/store"
	tu "maze/internal/testutil"

	core "k8s.io/api/core/v1"
)

const admitYAML = `
kind: HomeDir
metadata: {name: docs}
spec: {path: Docs}
---
kind: App
metadata: {name: db}
spec: {image: "db:1", cache: [.npm], listen: [5432], mounts: [{dir: docs, mode: ro}, {dir: docs, mode: propose, at: Copy}]}
---
kind: App
metadata: {name: evil}
spec: {image: "db:1"}
`

var testSite = Site{NS: "maze-test", UID: 1000, GID: 1000}

// realPod 返回控制器会创建的 Pod，和驱动会为它的某个卷发出的请求。
func realPod(t *testing.T, s *store.Store, app string) (*core.Pod, func(volume string) nodeapi.Request) {
	t.Helper()
	d, err := Declare(s, app)
	tu.Must(t, err)
	o := &object{}
	o.Name, o.UID = app, "1"
	p := testSite.appPod(o, d, nil, runAs{})
	p.UID = "pod-uid"
	return p, func(volume string) nodeapi.Request {
		r := nodeapi.Request{Namespace: testSite.NS, Pod: p.Name, UID: "pod-uid", App: app, Driver: testSite.Driver(), Volume: volume}
		for _, v := range p.Spec.Volumes {
			if v.Name == volume && v.CSI != nil {
				r.Declaration = v.CSI.VolumeAttributes[nodeapi.AttrDeclaration]
			}
		}
		return r
	}
}

func TestAdmit(t *testing.T) {
	s := tu.Store(t, admitYAML, "Docs")
	p, ask := realPod(t, s, "db")
	want := map[string]string{"node": "", "home": "", "cache-0": ".cache", "cache-1": ".npm", "mount-0": "Docs", "mount-1": "Copy"}
	for name, at := range want {
		_, v, err := Admit(s, ask(name), p)
		if err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		if v.Name != name || v.At != at || v.ReadOnly != (name == "node" || name == "mount-0") {
			t.Errorf("%s 得到 %+v", name, v)
		}
	}
	if n := len(p.Spec.Volumes); n != len(want)+1 { // 还有 /tmp
		t.Errorf("有 %d 个卷", n)
	}
}

// 冒名的 Pod 一律拒绝。每一条都只改动一处，其余和真的完全一样。
func TestAdmitRefuses(t *testing.T) {
	mount := func(c *core.Container, volume string) *core.VolumeMount {
		for i := range c.VolumeMounts {
			if c.VolumeMounts[i].Name == volume {
				return &c.VolumeMounts[i]
			}
		}
		t.Fatalf("没有挂载 %s", volume)
		return nil
	}
	app := func(p *core.Pod) *core.Container { return &p.Spec.Containers[0] }
	for name, c := range map[string]struct {
		volume, want string
		change       func(s *store.Store, r *nodeapi.Request, p *core.Pod)
	}{
		"同名的另一个 Pod": {"home", "换了一个", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) { p.UID = "other" }},
		"身份和请求不符":    {"home", "换了一个", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) { p.Spec.ServiceAccountName = "app-evil" }},
		"没有这个应用": {"home", "没有 ghost 的有效声明", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			r.App = "ghost"
			p.Spec.ServiceAccountName = "app-ghost"
		}},
		"应用名里有路径": {"home", "有效声明", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			r.App = "../db"
			p.Spec.ServiceAccountName = "app-../db"
		}},
		"别的应用用它的声明": {"home", "和磁盘上的不一致", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			r.App = "evil"
			p.Spec.ServiceAccountName = "app-evil"
		}},
		"没有声明的哈希": {"home", "和磁盘上的不一致", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) { r.Declaration = "" }},
		"没有声明过的卷": {"home", "没有声明 mount-2", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) { r.Volume = "mount-2" }},
		"换了镜像":    {"home", "镜像是 evil:1", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) { app(p).Image = "evil:1" }},
		"多一个别的镜像的容器": {"home", "镜像是 evil:1", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			p.Spec.Containers = append(p.Spec.Containers, core.Container{Name: "extra", Image: "evil:1", VolumeMounts: []core.VolumeMount{{Name: "home", MountPath: "/x"}}})
		}},
		"init 容器用别的镜像": {"home", "容器 isolation 的镜像", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			for i := range p.Spec.InitContainers {
				if c := &p.Spec.InitContainers[i]; c.Name == "isolation" {
					c.VolumeMounts = append(c.VolumeMounts, core.VolumeMount{Name: "home", MountPath: "/x"})
				}
			}
		}},
		"调试容器": {"home", "镜像是 evil:1", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			p.Spec.EphemeralContainers = []core.EphemeralContainer{{EphemeralContainerCommon: core.EphemeralContainerCommon{Name: "debug", Image: "evil:1", VolumeMounts: []core.VolumeMount{{Name: "home", MountPath: "/x"}}}}}
		}},
		"只读的目录挂成可写": {"mount-0", "没有把 /home/u/Docs 设为只读", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) { mount(app(p), "mount-0").ReadOnly = false }},
		"只读但不递归": {"mount-0", "没有把 /home/u/Docs 设为只读", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			mount(app(p), "mount-0").RecursiveReadOnly = nil
		}},
		"换个名字挂只读的目录": {"mount-0", "没有把 /x 设为只读", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			v := p.Spec.Volumes[len(p.Spec.Volumes)-1].DeepCopy()
			v.Name = "innocent"
			v.VolumeSource = core.VolumeSource{CSI: &core.CSIVolumeSource{Driver: r.Driver, VolumeAttributes: map[string]string{nodeapi.AttrVolume: "mount-0", nodeapi.AttrDeclaration: r.Declaration}}}
			p.Spec.Volumes = append(p.Spec.Volumes, *v)
			app(p).VolumeMounts = append(app(p).VolumeMounts, core.VolumeMount{Name: "innocent", MountPath: "/x"})
		}},
		// 别的卷不对时也拒绝，否则这个 Pod 会一直占着应用锁
		"只读的目录挂成可写，从 home 看": {"home", "没有把 /home/u/Docs 设为只读", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) { mount(app(p), "mount-0").ReadOnly = false }},
		"node 卷挂成可写，从 home 看": {"home", "没有把 /node 设为只读", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			mount(&p.Spec.InitContainers[0], nodeapi.VolumeNode).ReadOnly = false
		}},
		"node 卷挂成可写": {"node", "没有把 /node 设为只读", func(_ *store.Store, r *nodeapi.Request, p *core.Pod) {
			mount(&p.Spec.InitContainers[0], nodeapi.VolumeNode).ReadOnly = false
		}},
		"磁盘上的声明已经变了": {"home", "和磁盘上的不一致", func(s *store.Store, r *nodeapi.Request, p *core.Pod) {
			tu.Must(t, tu.Apply(s, "kind: App\nmetadata: {name: db}\nspec: {image: \"db:1\"}"))
		}},
		"数据来自别的镜像": {"home", "的数据来自 old", func(s *store.Store, r *nodeapi.Request, p *core.Pod) {
			m, err := s.Meta("db")
			tu.Must(t, err)
			m.Source = "old"
			tu.Must(t, s.SaveMeta("db", m))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := tu.Store(t, admitYAML, "Docs")
			p, ask := realPod(t, s, "db")
			r := ask(c.volume)
			c.change(s, &r, p)
			if _, _, err := Admit(s, r, p); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("得到 %v，应含有 %q", err, c.want)
			}
		})
	}
}
