.PHONY: build test install clean

PREFIX ?= $(HOME)/.local/bin

build:
	go build -trimpath -ldflags "-s -w" -o smie ./cmd/smie

test:
	go test ./...

# The binary is replaced by rename, because macOS kills a running program whose file is overwritten.
install: build
	mkdir -p $(PREFIX)
	cp smie $(PREFIX)/smie.new
	mv $(PREFIX)/smie.new $(PREFIX)/smie

clean:
	rm -f smie
