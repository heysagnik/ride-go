.PHONY: run build test test-short vet migrate

run:
	go run ./cmd/api serve

build:
	go build -trimpath -o bin/ride ./cmd/api

test:
	go test -count=1 ./...

test-short:
	go test -short -count=1 ./...

vet:
	gofmt -l . && go vet ./...

migrate:
	go run ./cmd/api migrate
