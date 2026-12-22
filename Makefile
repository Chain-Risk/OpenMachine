ARCH ?= $(shell uname -m)
PROFILE ?= dev
BIN_DIR ?= bin

.PHONY: all build agent go-bins image test bench clean

all: build

build: agent go-bins

agent:
	@mkdir -p $(BIN_DIR)
	cargo build --release --target x86_64-unknown-linux-musl -p openmachine-agent
	cp target/x86_64-unknown-linux-musl/release/openmachine-agent $(BIN_DIR)/openmachine-agent

go-bins: cmd/openmachine-cli cmd/openmachine-hostd cmd/openmachine-edge

	@mkdir -p $(BIN_DIR)
	go build -o $(BIN_DIR)/openmachine ./cmd/openmachine-cli
	go build -o $(BIN_DIR)/openmachine-hostd ./cmd/openmachine-hostd
	go build -o $(BIN_DIR)/openmachine-edge ./cmd/openmachine-edge

image: agent
	PROFILE=$(PROFILE) ARCH=$(ARCH) ./image/build-rootfs.sh

test:
	cargo test
	go test -race ./...

bench:
	go test -run='^$$' -bench=. -benchmem -benchtime=1s ./internal/config ./internal/finops ./internal/storage

clean:
	rm -rf $(BIN_DIR) image/out target
