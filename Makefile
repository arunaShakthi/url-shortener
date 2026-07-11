.PHONY: run docker-up docker-down test test-integration lint clean

run:
	go run cmd/server/main.go

docker-up:
	docker-compose up -d

docker-down:
	docker-compose down

test:
	go test -v ./internal/...

test-integration:
	go test -v -tags=integration ./test/integration/...

lint:
	go vet ./...
	go fmt ./...

clean:
	go clean
