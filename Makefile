BIN := bin/freeai-gateway
IMAGE ?= freeai-gateway:latest

.PHONY: all build run test vet fmt clean docker docker-run compose-up compose-down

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

docker:
	docker build -t $(IMAGE) .

docker-run:
	docker run --rm -p "$${HOST_PORT:-8080}:8080" \
		-e GATEWAY_API_KEY="$${GATEWAY_API_KEY:?set GATEWAY_API_KEY to a fixed bearer token}" \
		$(IMAGE)

compose-up:
	docker compose up -d --build

compose-down:
	docker compose down

clean:
	rm -rf bin
