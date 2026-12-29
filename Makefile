export GOFLAGS = -buildvcs=false

build:
	go build -o bin/maze ./cmd/maze

# 端到端测试需要 docker 和 alpine 镜像；加 -short 跳过它们
test: build
	go vet ./...
	go test ./...

.PHONY: build test
