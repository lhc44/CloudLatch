APP := cloudlatch
DIST := dist
LDFLAGS := -s -w

.PHONY: all test build-server build-agent build-cli build-uidaemon clean

all: test build-server build-agent build-cli build-uidaemon

build-uidaemon:
	@SDK="$${ANDROID_SDK_ROOT:-/usr/local/lib/android/sdk}"; \
	ANDROID_JAR=$$(ls -1 "$$SDK"/platforms/android-*/android.jar 2>/dev/null | sort -V | tail -n 1); \
	D8_BIN=$$(ls -1 "$$SDK"/build-tools/*/d8 2>/dev/null | sort -V | tail -n 1); \
	if command -v javac >/dev/null 2>&1 && [ -n "$$ANDROID_JAR" ] && [ -n "$$D8_BIN" ]; then \
		mkdir -p $(DIST) /tmp/uidaemon_cls; \
		javac --release 11 -cp "$$ANDROID_JAR" -d /tmp/uidaemon_cls android/uidaemon/UiDaemon.java; \
		"$$D8_BIN" --min-api 24 --output $(DIST)/$(APP)-ui.jar /tmp/uidaemon_cls/io/cloudlatch/*.class; \
		rm -rf /tmp/uidaemon_cls; \
		ls -lh $(DIST)/$(APP)-ui.jar; \
	else \
		echo "Skipping build-uidaemon (Android SDK / javac not present locally)"; \
	fi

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
