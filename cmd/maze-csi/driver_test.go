package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"maze/internal/nodeapi"
	tu "maze/internal/testutil"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// 这些请求在看 Pod 之前就该拒绝，也不能占用应用。
func TestPublishRefuses(t *testing.T) {
	d := &driver{Driver: nodeapi.Driver{Name: "x", Namespace: "maze-1"}, apps: map[string]*holder{}}
	good := map[string]string{"ephemeral": "true", "pod.namespace": "maze-1", "pod.name": "app-db", "pod.uid": "u", "serviceAccount.name": "app-db"}
	const target = podsDir + "/u/volumes/kubernetes.io~csi/home/mount"
	for _, c := range []struct{ target, key, value, want string }{
		{"/etc", "", "", "目标"},
		{podsDir, "", "", "目标"},
		{podsDir + "/u/../../../../../etc", "", "", "目标"},
		{podsDir + "-other/x", "", "", "目标"},
		{target, "ephemeral", "false", "内联卷"},
		{target, "ephemeral", "", "内联卷"},
		{target, "pod.namespace", "maze-1-system", "命名空间"},
		{target, "pod.namespace", "default", "命名空间"},
		{target, "serviceAccount.name", "default", "不是应用的身份"},
		{target, "serviceAccount.name", "app-", "不是应用的身份"},
		{target, "serviceAccount.name", "app-../db", "不是应用的身份"},
		{target, "serviceAccount.name", "db", "不是应用的身份"},
		{target, "pod.uid", "", "缺少"},
	} {
		attr := map[string]string{nodeapi.AttrVolume: nodeapi.VolumeHome}
		for k, v := range good {
			attr["csi.storage.k8s.io/"+k] = v
		}
		if c.key != "" {
			attr["csi.storage.k8s.io/"+c.key] = c.value
		}
		err := d.publish(context.Background(), c.target, attr)
		if code := status.Code(err); (code != codes.PermissionDenied && code != codes.InvalidArgument) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v：%v", c, err)
		}
	}
	if len(d.apps) > 0 {
		t.Errorf("占用了应用：%v", d.apps)
	}
}

// 应用锁从第一个卷挂载开始，到最后一个卷卸载为止，期间别的 Pod 和 maze 命令都拿不到。
func TestHold(t *testing.T) {
	s := tu.Store(t, "")
	d := &driver{s: s, apps: map[string]*holder{}}
	soon := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}
	rec := func(pod, volume string) record {
		return record{App: "db", Pod: pod, Target: filepath.Join(podsDir, pod, volume)}
	}
	locked := func() bool {
		un, err := s.LockApp("db")
		if err == nil {
			un()
		}
		return err != nil
	}
	tu.Must(t, d.hold(soon(), rec("p1", "home")))
	tu.Must(t, d.hold(soon(), rec("p1", "mount-0")))
	if err := d.hold(soon(), rec("p2", "home")); err == nil {
		t.Error("两个 Pod 同时占用了应用")
	}
	d.release(rec("p1", "home"))
	d.release(rec("p2", "home")) // 没有占用过，不能影响别人
	if !locked() {
		t.Error("还有一个卷没卸载，锁就放开了")
	}
	d.release(rec("p1", "mount-0"))
	if locked() {
		t.Error("全部卸载后锁没有放开")
	}
	// 别人马上就用完时，等一会儿就能拿到
	un, err := s.LockApp("db")
	tu.Must(t, err)
	time.AfterFunc(100*time.Millisecond, un)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tu.Must(t, d.hold(ctx, rec("p2", "home")))
	d.release(rec("p2", "home"))
}
