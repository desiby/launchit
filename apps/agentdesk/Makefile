.PHONY: build test vet run

build:
	CGO_ENABLED=0 go build -ldflags="-s -w" -o agentdesk .

test:
	go test ./...

vet:
	go vet ./...

# Local run with fictional demo data kept in ./data
run:
	DATA_DIR=./data PORT=8090 go run .
