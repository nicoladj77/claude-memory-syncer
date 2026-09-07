BIN := bin/memsync
DIST := dist

.PHONY: build test dist install clean

build:
	go build -o $(BIN) ./cmd/memsync

test:
	go vet ./... && go test ./...

dist:
	mkdir -p $(DIST)
	GOOS=darwin  GOARCH=arm64 go build -o $(DIST)/memsync-darwin-arm64      ./cmd/memsync
	GOOS=darwin  GOARCH=amd64 go build -o $(DIST)/memsync-darwin-amd64      ./cmd/memsync
	GOOS=linux   GOARCH=amd64 go build -o $(DIST)/memsync-linux-amd64       ./cmd/memsync
	GOOS=linux   GOARCH=arm64 go build -o $(DIST)/memsync-linux-arm64       ./cmd/memsync
	GOOS=windows GOARCH=amd64 go build -o $(DIST)/memsync-windows-amd64.exe ./cmd/memsync

# Installs the binary for the current machine into ~/.local/bin.
install: build
	mkdir -p $(HOME)/.local/bin
	cp $(BIN) $(HOME)/.local/bin/memsync

clean:
	rm -rf $(BIN) $(DIST)
