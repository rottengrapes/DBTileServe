.PHONY: help build run test fmt vet tidy clean docker-build docker-up docker-down

BINARY_NAME := dbtile_serve

help:
	@echo "dbtile_serve development targets:"
	@echo "  make build        - Compile the dbtile_serve binary"
	@echo "  make run          - Build and run the server locally"
	@echo "  make test         - Run automated unit tests"
	@echo "  make fmt          - Format all Go source files"
	@echo "  make vet          - Run Go vet static analysis"
	@echo "  make tidy         - Download and prune module dependencies"
	@echo "  make clean        - Remove built binaries"
	@echo "  make docker-build - Build Docker image using build.sh"
	@echo "  make docker-up    - Start server in Docker Compose"
	@echo "  make docker-down  - Stop Docker Compose containers"

build:
	go build -o $(BINARY_NAME) .

run: build
	./$(BINARY_NAME)

test:
	go test -v ./...

fmt:
	go fmt ./...

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -f $(BINARY_NAME)

docker-build:
	./build.sh

docker-up:
	docker compose up --build -d

docker-down:
	docker compose down
