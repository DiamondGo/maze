export GOFLAGS = -buildvcs=false
# 这些程序会被挂进空的容器里运行，必须静态链接
export CGO_ENABLED = 0

build:
	go build -o bin/ ./cmd/maze ./cmd/maze-csi ./cmd/maze-node

# 端到端测试需要 docker 和 alpine 镜像；加 -short 跳过它们。
# k3s 的部分要先运行 make k3s-up，否则会跳过
test: build
	go vet ./...
	go test ./...

k3s-up:
	mkdir -p .test-tmp /tmp/maze-far
	hack/k3s.sh up .test-tmp /tmp/maze-far
	docker image inspect alpine:latest >/dev/null 2>&1 || docker pull -q alpine:latest
	hack/k3s.sh load alpine:latest

k3s-down:
	hack/k3s.sh down

.PHONY: build test k3s-up k3s-down
