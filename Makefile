BIN := bin/freeai-gateway

.PHONY: all build run test vet fmt clean

all: build

build:
	go build -trimpath -ldflags="-s -w" -o $(BIN) ./cmd/gateway

run:
	go run ./cmd/gateway

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal

clean:
	rm -rf bin
