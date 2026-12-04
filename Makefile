VERSION ?= v0.1.0
LDFLAGS := -s -w -X github.com/launchit/launchit/internal/version.Version=$(VERSION)

.PHONY: build test vet dist clean
build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/launchit ./cmd/launchit

test:
	go test ./...

# Integration test for the Postgres driver needs a database:
#   LAUNCHIT_TEST_DSN=postgres://u:p@127.0.0.1:5432/db?sslmode=disable make test

vet:
	go vet ./...

dist:
	for arch in amd64 arm64; do \
	  CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -ldflags "$(LDFLAGS)" -o dist/launchit-linux-$$arch ./cmd/launchit; \
	done

clean:
	rm -rf bin dist
