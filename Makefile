.PHONY: build test install clean

VERSION ?= 1.1.0
PREFIX ?= $(HOME)/.local/bin
LDFLAGS := -s -w -X github.com/beint-no/smie/internal/cli.Version=$(VERSION)

build:
	go build -ldflags "$(LDFLAGS)" -o smie ./cmd/smie

test:
	go test -race ./...

install: build
	mkdir -p $(PREFIX)
	cp smie $(PREFIX)/smie

clean:
	rm -f smie
