BIN := bin/bevin
NODE_BIN := bin/bevin-node
FS_BIN := bin/bevin-fs
# FS_EMBED is the bevin-fs helper as EMBEDDED in the server binary (the
# design log's FILE HELPER section — single-binary deploy): a build
# artifact at the go:embed path. Every server build rebuilds it first
# (make embed-fs); it is never committed.
FS_EMBED := internal/fsbin/bevin-fs

.PHONY: build build-node build-fs build-linux build-windows run test check tidy clean embed-fs

# embed-fs: build the in-container file helper into the path the server
# embeds it from. The server materializes this into each container at
# helper start; NOTHING is shipped next to the server.
embed-fs:
	go build -o $(FS_EMBED) ./cmd/bevin-fs

build: embed-fs
	go build -o $(BIN) ./cmd/bevin

# build-fs: standalone helper builds (debugging the helper in isolation —
# the deploy never needs them, the server carries its own copy). Same
# cross-compile discipline as the node.
build-fs:
	go build -o $(FS_BIN) ./cmd/bevin-fs
	GOOS=windows GOARCH=amd64 go build -o $(FS_BIN)-windows-amd64.exe ./cmd/bevin-fs
	GOOS=linux GOARCH=amd64 go build -o $(FS_BIN)-linux-amd64 ./cmd/bevin-fs

# build-node: the BEVIN NODE daemon (a separate binary from the server —
# it runs on the USER's machines, pairs outbound to a bevin server, and
# drives their local apps). Same cross-compile discipline as the server
# (the node's v1 capture platform is windows).
build-node:
	go build -o $(NODE_BIN) ./cmd/bevin-node
	GOOS=windows GOARCH=amd64 go build -o $(NODE_BIN)-windows-amd64.exe ./cmd/bevin-node
	GOOS=linux GOARCH=amd64 go build -o $(NODE_BIN)-linux-amd64 ./cmd/bevin-node

# build-linux / build-windows: cross-compiled server builds. Each first
# builds the helper FOR THAT PLATFORM into the embed path (the embed is
# raw bytes — the platform must match the server, not the build host),
# then the server.
build-linux:
	GOOS=linux GOARCH=amd64 go build -o $(FS_EMBED) ./cmd/bevin-fs
	GOOS=linux GOARCH=amd64 go build -o $(BIN)-linux-amd64 ./cmd/bevin

build-windows:
	GOOS=windows GOARCH=amd64 go build -o $(FS_EMBED) ./cmd/bevin-fs
	GOOS=windows GOARCH=amd64 go build -o $(BIN)-windows-amd64.exe ./cmd/bevin

run: embed-fs
	go run ./cmd/bevin

test: embed-fs
	go test ./...

# check: vet under BOTH the host GOOS and windows — the windows-tagged
# files (the HCS check, the CPUID asm stub, the windows tests) only
# compile under GOOS=windows, so host-only vetting misses their bugs
# (the CPUID asm ABI bug slipped through this way).
check: embed-fs
	go vet ./...
	GOOS=windows GOARCH=amd64 go vet ./...

tidy:
	go mod tidy

clean:
	rm -rf bin $(FS_EMBED)
