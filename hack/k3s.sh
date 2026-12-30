#!/bin/sh
# 在 Docker 里运行一个单机 k3s，供开发和测试使用。不需要 root，不改宿主机的服务和防火墙规则。
#
#   hack/k3s.sh up <目录>...   启动。应用要用到的目录（MAZE_ROOT、各个 storage）都要列出来
#   hack/k3s.sh down           删除容器和它的数据卷。用户的目录不受影响
#   hack/k3s.sh load <镜像>    把本机 Docker 里的镜像导入 k3s
#
# kubeconfig 写到 .k3s/kubeconfig.yaml，里面有集群管理员凭证。
set -eu
name=maze-k3s
image=rancher/k3s:v1.37.4-k3s1
port=${MAZE_K3S_PORT:-6445}
here=$(cd "$(dirname "$0")/.." && pwd)
conf=$here/.k3s/kubeconfig.yaml

case ${1:-} in
up)
	shift
	[ $# -gt 0 ] || { echo "请列出应用要用到的目录" >&2; exit 1; }
	n=$#
	while [ "$n" -gt 0 ]; do # 每个目录在 k3s 里的路径和宿主机上相同
		d=$(realpath -e "$1"); shift
		set -- "$@" --mount "type=bind,src=$d,dst=$d"
		n=$((n - 1))
	done
	# maze 自带网络策略以外不需要的组件都关掉。Pod 之间要能看到 maze-node 挂的 overlay，所以把挂载设为共享
	docker run -d --name $name --hostname $name --privileged \
		--publish "127.0.0.1:$port:6443" --tmpfs /run --tmpfs /var/run \
		--volume $name-data:/var/lib/rancher/k3s --volume $name-kubelet:/var/lib/kubelet \
		"$@" --entrypoint /bin/sh $image -c \
		'mount --make-rshared / && exec k3s server --disable=traefik,servicelb,metrics-server,local-storage,coredns \
			--disable-helm-controller --disable-cloud-controller --tls-san=127.0.0.1 --kubelet-arg=pod-max-pids=512 \
			--kube-apiserver-arg=feature-gates=PodLogsQuerySplitStreams=true --kubelet-arg=feature-gates=PodLogsQuerySplitStreams=true' >/dev/null
	i=0
	# 节点显示 Ready 之后，网络组件还要一会儿才好
	until docker exec $name sh -c "test -f /run/flannel/subnet.env &&
		kubectl get node $name -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}{.spec.taints}'" 2>/dev/null | grep -qx True; do
		i=$((i + 1))
		[ $i -lt 90 ] || { echo "k3s 没有启动成功，查看：docker logs $name" >&2; exit 1; }
		sleep 1
	done
	mkdir -p "$here/.k3s"
	(umask 077; docker exec $name sed "s#https://127.0.0.1:6443#https://127.0.0.1:$port#" /etc/rancher/k3s/k3s.yaml >"$conf")
	echo "k3s 已启动。让一个 maze 目录使用它：maze runtime k3s $conf"
	;;
down)
	docker rm -f $name >/dev/null
	docker volume rm $name-data $name-kubelet >/dev/null
	;;
load)
	docker save "$2" | docker exec -i $name ctr -n k8s.io images import -
	;;
*)
	sed -n '2,8p' "$0" >&2
	exit 1
	;;
esac
