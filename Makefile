VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X central-server/internal/config.Version=$(VERSION)
ADMIN_PASSWORD ?= admin12345
export CGO_ENABLED = 0

.PHONY: all build vet test check run sim demo build-linux docker clean

all: check build

build:
	go build -ldflags "$(LDFLAGS)" -o bin/ ./cmd/...

vet:
	go vet ./...

test:
	go test ./...

check: vet test

run:
	ADMIN_PASSWORD=$(ADMIN_PASSWORD) go run ./cmd/server

sim:
	SIM_ADMIN_PASSWORD=$(ADMIN_PASSWORD) go run ./cmd/simulator -provision

# Сервер + 8 симулированных теплиц одной командой. Демо-страница: http://localhost:8080/demo/
demo: build
	@trap 'kill 0' INT TERM EXIT; \
	ADMIN_PASSWORD=$(ADMIN_PASSWORD) ./bin/server & \
	SIM_ADMIN_PASSWORD=$(ADMIN_PASSWORD) ./bin/simulator -provision & \
	wait

build-linux:
	GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o bin/linux-amd64/ ./cmd/...
	GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o bin/linux-arm64/ ./cmd/...

docker:
	docker compose up --build

clean:
	rm -rf bin data
