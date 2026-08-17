.PHONY: build run fmt vet test docker-build docker-run

build:
	go build ./...

run:
	go run ./cmd/server

fmt:
	go fmt ./...

vet:
	go vet ./...

test:
	go test -timeout=120s -count=1 ./...

docker-build:
	docker build -t evbattery:0.1.0 .

docker-run:
	docker run --rm -p 57548:57548 evbattery:0.1.0
