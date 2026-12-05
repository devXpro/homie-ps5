.PHONY: lint test build

lint:
	golangci-lint run ./...

test:
	go test -race ./...

build:
	go build -o bin/homie-ps5 ./cmd/homie-ps5
