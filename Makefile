BINARY := oc-vmfix
INSTALL_DIR := /usr/local/bin
GOOS ?= linux
GOARCH ?= amd64

.PHONY: build build-windows test vet clean install

build:
	mkdir -p bin
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o bin/$(BINARY) ./cmd/oc-vmfix

build-windows:
	mkdir -p bin
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/$(BINARY).exe ./cmd/oc-vmfix

test:
	go test -v ./...

vet:
	go vet ./...

clean:
	rm -rf bin

install: build
	install -m 0755 bin/$(BINARY) $(INSTALL_DIR)/$(BINARY)
