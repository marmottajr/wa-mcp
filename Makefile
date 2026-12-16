.PHONY: test vet build image up down logs key-agent fuzz
test:
	go test -race ./...
vet:
	go vet ./...
fuzz:
	go test -run=^$$ -fuzz=FuzzVerify -fuzztime=30s ./internal/signedurl/
	go test -run=^$$ -fuzz=FuzzParseToken -fuzztime=30s ./internal/auth/
build:
	CGO_ENABLED=0 go build -trimpath -o bin/wa-mcp ./cmd/wa-mcp
image:
	docker compose build wa-mcp
up:
	docker compose up -d
down:
	docker compose down
logs:
	docker compose logs -f --tail=200
