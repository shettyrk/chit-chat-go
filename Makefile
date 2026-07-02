SERVICES := gateway user-service chat-service message-service presence-service notification-service
BUILD_DIR ?= bin

.PHONY: help fmt fmt-check tidy tidy-check vet test build ci docker-build compose-up compose-down compose-logs clean

help:
	@printf '%s\n' \
		'Targets:' \
		'  fmt           Format Go code' \
		'  fmt-check     Verify Go formatting' \
		'  tidy          Update go.mod and go.sum' \
		'  tidy-check    Verify module files are tidy' \
		'  vet           Run go vet' \
		'  test          Run Go tests' \
		'  build         Build all service binaries into ./bin' \
		'  ci            Run local CI checks' \
		'  docker-build  Build all service Docker images' \
		'  compose-up    Start the local stack' \
		'  compose-down  Stop the local stack' \
		'  clean         Remove local build outputs'

fmt:
	gofmt -w ./cmd ./internal

fmt-check:
	@test -z "$$(gofmt -l ./cmd ./internal)"

tidy:
	go mod tidy

tidy-check:
	go mod tidy
	git diff --exit-code go.mod go.sum

vet:
	go vet ./...

test:
	go test ./...

build:
	@mkdir -p $(BUILD_DIR)
	@for service in $(SERVICES); do \
		echo "building $$service"; \
		go build -o "$(BUILD_DIR)/$$service" ./cmd/$$service; \
	done

ci: fmt-check tidy-check vet test build

docker-build:
	@for service in $(SERVICES); do \
		echo "docker building $$service"; \
		docker build --build-arg SERVICE=$$service -t chit-chat-go-$$service:local .; \
	done

compose-up:
	docker compose up -d --build

compose-down:
	docker compose down

compose-logs:
	docker compose logs -f

clean:
	rm -rf $(BUILD_DIR) coverage.out
