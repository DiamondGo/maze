package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"maze/internal/spec"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// App 自定义资源的 API 组。集群里的 App 是磁盘上声明的副本，加上"要不要在后台运行"。
const (
	group      = "maze.local"
	apiVersion = group + "/v1"
)

type object struct {
	meta.TypeMeta   `json:",inline"`
	meta.ObjectMeta `json:"metadata"`
	Spec            objectSpec   `json:"spec"`
	Status          objectStatus `json:"status,omitzero"`
}

type objectSpec struct {
	Declaration `json:",inline"`
	Running     bool `json:"running,omitempty"`
}

type objectStatus struct {
	ObservedGeneration int64  `json:"observedGeneration,omitempty"` // 控制器已经按哪一版声明更新了网络权限
	Phase              string `json:"phase,omitempty"`
	Message            string `json:"message,omitempty"`
}

func (o *object) owns() []meta.OwnerReference {
	return []meta.OwnerReference{{APIVersion: apiVersion, Kind: "App", Name: o.Name, UID: o.UID, Controller: ptr(true)}}
}

// decode 严格解析声明，和磁盘上的 YAML 一样：不认识的字段要报错，不能悄悄忽略。
func (o *object) decode(raw json.RawMessage) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&o.Spec); err != nil {
		return err
	}
	if o.Spec.App == nil {
		return errors.New("缺少 app")
	}
	if err := spec.CheckName(o.Name); err != nil {
		return err
	}
	return o.Spec.App.Check()
}

// cluster 是访问集群的公共部分，命令行和控制器都用它。
type cluster struct {
	Site
	c   *kubernetes.Clientset
	cfg *rest.Config
}

func (k *cluster) raw(ctx context.Context, verb, path string, ct types.PatchType, body []byte, params ...string) ([]byte, error) {
	r := k.c.CoreV1().RESTClient().Verb(verb).AbsPath(path).SetHeader("Accept", "application/json")
	for i := 0; i+1 < len(params); i += 2 {
		r = r.Param(params[i], params[i+1])
	}
	if body != nil {
		r = r.SetHeader("Content-Type", string(ct)).Body(body)
	}
	return r.DoRaw(ctx)
}

// apply 创建或更新一个对象，path 是它的完整地址。以前写过、现在不写的字段会被去掉。
func (k *cluster) apply(ctx context.Context, path string, o any) ([]byte, error) {
	b, err := k.raw(ctx, "PATCH", path, types.ApplyPatchType, encode(o), "fieldManager", "maze", "force", "true")
	if err != nil {
		return nil, fmt.Errorf("%s：%w", path, err)
	}
	return b, nil
}

func (k *cluster) appPath(name string) string {
	p := "/apis/" + apiVersion + "/namespaces/" + k.NS + "/apps"
	if name != "" {
		p += "/" + name
	}
	return p
}

func (k *cluster) object(ctx context.Context, name string) (*object, error) {
	b, err := k.raw(ctx, "GET", k.appPath(name), "", nil)
	if err != nil {
		return nil, err
	}
	o := &object{}
	return o, json.Unmarshal(b, o)
}

// objects 列出全部 App。不合法的声明放在 bad 里。
func (k *cluster) objects(ctx context.Context) (good []*object, bad map[*object]error, err error) {
	b, err := k.raw(ctx, "GET", k.appPath(""), "", nil)
	if err != nil {
		return nil, nil, err
	}
	var l struct {
		Items []struct {
			object
			Spec json.RawMessage `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, nil, err
	}
	bad = map[*object]error{}
	for i := range l.Items {
		o := &l.Items[i].object
		if err := o.decode(l.Items[i].Spec); err != nil {
			bad[o] = err
		} else {
			good = append(good, o)
		}
	}
	return good, bad, nil
}

// setRunning 改变"要不要在后台运行"。它和声明由不同的一方管理，更新声明不会影响它。
func (k *cluster) setRunning(ctx context.Context, name string, on bool) error {
	b := encode(map[string]any{"spec": map[string]any{"running": on}})
	_, err := k.raw(ctx, "PATCH", k.appPath(name), types.MergePatchType, b, "fieldManager", "maze-run")
	return err
}

// targets 返回应用所连接的各个应用的地址。
// 不用集群的 DNS：那样应用能查到所有服务，还能借查询外传数据。
func (k *cluster) targets(ctx context.Context, a *spec.App) (map[string]string, error) {
	ips := map[string]string{}
	for _, c := range a.Connect {
		if ips[c.App] != "" {
			continue
		}
		svc, err := k.c.CoreV1().Services(k.NS).Get(ctx, "app-"+c.App, meta.GetOptions{}) // 控制器已经建好
		if err != nil {
			return nil, err
		}
		ips[c.App] = svc.Spec.ClusterIP
	}
	return ips, nil
}

func timeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func status(all []core.ContainerStatus, name string) *core.ContainerStatus {
	for i := range all {
		if all[i].Name == name {
			return &all[i]
		}
	}
	return nil
}

func ignoreNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
