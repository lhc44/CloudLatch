APP := cloudlatch
DIST := dist
LDFLAGS := -s -w

.PHONY: all test build-server build-agent build-cli clean

all: test build-server build-agent build-cli

test:
	go test -v ./...

build-server:
	mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(DIST)/$(APP)-server-linux-amd64 ./cmd/cloudlatch-server

build-agent:
	mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o $(DIST)/$(APP)-agent-android-arm64 ./cmd/cloudlatch-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(DIST)/$(APP)-agent-linux-amd64 ./cmd/cloudlatch-agent

build-cli:
	mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(DIST)/$(APP)-cli-linux-amd64 ./cmd/cloudlatch-cli
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(DIST)/$(APP)-cli-windows-amd64.exe ./cmd/cloudlatch-cli
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o $(DIST)/$(APP)-cli-darwin-arm64 ./cmd/cloudlatch-cli
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(DIST)/$(APP)-cli-darwin-amd64 ./cmd/cloudlatch-cli

clean:
	rm -rf $(DIST)
