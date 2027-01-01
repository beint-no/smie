.PHONY: build smie test install version clean

PREFIX ?= $(HOME)/.local/bin

build smie:
	go build -trimpath -ldflags "-s -w" -o smie ./cmd/smie

test:
	go test ./...

# The binary is replaced by rename, because macOS kills a running program whose file is overwritten.
install: build
	mkdir -p $(PREFIX)
	cp smie $(PREFIX)/smie.new
	mv $(PREFIX)/smie.new $(PREFIX)/smie

# Smie and its libraries have one version.
version:
	@test -n "$(V)" || { echo "Usage: make version V=X.Y.Z" >&2; exit 1; }
	perl -pi -e 's/^(\s*Version\s*= )"[^"]*"/$$1"$(V)"/' internal/cli/cli.go
	perl -pi -e 's/^version = "[^"]*"/version = "$(V)"/' vev/smie.toml thim/smie.toml riss/smie.toml pgway/smie.toml

clean:
	rm -f smie
