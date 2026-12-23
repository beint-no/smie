.PHONY: build test install clean

VERSION ?= 2.0.0
LDFLAGS := -s -w -X github.com/beint-no/smie/internal/cli.Version=$(VERSION)

build:
	go build -ldflags "$(LDFLAGS)" -o smie ./cmd/smie

test:
	go test -race ./...

install: build
	cp smie /usr/local/bin/smie

clean:
	rm -f smie
