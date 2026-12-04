BIN := bin/bevin
NODE_BIN := bin/bevin-node
FS_BIN := bin/bevin-fs

.PHONY: build build-node build-fs build-linux build-windows run test check tidy clean

build:
	go build -o $(BIN) ./cmd/bevin

# build-fs: the in-container FILE HELPER (the design log's FILE HELPER
# section — one static no-cgo binary per platform, shipped NEXT TO the
# bevin binary; the backends copy it into their containers at helper
# start). Same cross-compile discipline as the node.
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

build-linux:
	GOOS=linux GOARCH=amd64 go build -o $(BIN)-linux-amd64 ./cmd/bevin
	GOOS=linux GOARCH=amd64 go build -o $(FS_BIN) ./cmd/bevin-fs

build-windows:
	GOOS=windows GOARCH=amd64 go build -o $(BIN)-windows-amd64.exe ./cmd/bevin
	GOOS=windows GOARCH=amd64 go build -o $(FS_BIN)-windows-amd64.exe ./cmd/bevin-fs

run:
	go run ./cmd/bevin

test:
	go test ./...

# check: vet under BOTH the host GOOS and windows — the windows-tagged
# files (the HCS check, the CPUID asm stub, the windows tests) only
# compile under GOOS=windows, so host-only vetting misses their bugs
# (the CPUID asm ABI bug slipped through this way).
check:
	go vet ./...
	GOOS=windows GOARCH=amd64 go vet ./...

tidy:
	go mod tidy

clean:
	rm -rf bin
