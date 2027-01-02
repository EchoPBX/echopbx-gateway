# ===== Config =====
MODULE          ?= github.com/EchoPBX/echopbx-gateway
MAIN_PKG        ?= ./cmd/gateway
BIN_NAME        ?= echopbx-gateway

# Solo linux/arm64 (de momento)
TARGETS         ?= linux/arm64

INSTALL_PREFIX  ?= /usr/local
SYSTEMD_DIR     ?= /lib/systemd/system

# Variables de ldflags presentes en tu main (ajústalas si usas otros nombres)
LD_VERSION_VAR  ?= main.version
LD_COMMIT_VAR   ?= main.commit
LD_DATE_VAR     ?= main.buildDate

# ===== Derived =====
VERSION         ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0)
COMMIT          := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE            := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS         := -s -w -X '$(LD_VERSION_VAR)=$(VERSION)' -X '$(LD_COMMIT_VAR)=$(COMMIT)' -X '$(LD_DATE_VAR)=$(DATE)'

BUILD_DIR       := build
BIN_DIR         := $(BUILD_DIR)/bin
REL_DIR         := $(BUILD_DIR)/release
UNIT_FILE       := packaging/echopbx-gateway.service

# ===== Default =====
.PHONY: all
all: build

# ===== Deps =====
.PHONY: deps
deps:
	@go mod tidy

# ===== Build host =====
.PHONY: build
build: deps
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/$(BIN_NAME) $(MAIN_PKG)
	@echo "OK -> $(BIN_DIR)/$(BIN_NAME)"

# ===== Cross build (linux/arm64) =====
.PHONY: release
release: deps
	@mkdir -p $(REL_DIR)
	@for tgt in $(TARGETS); do \
	  GOOS=$${tgt%/*}; GOARCH=$${tgt#*/}; \
	  OUT="$(REL_DIR)/$(BIN_NAME)-$${GOOS}-$${GOARCH}"; \
	  echo "-> Building $$OUT"; \
	  CGO_ENABLED=0 GOOS=$$GOOS GOARCH=$$GOARCH go build -trimpath -ldflags "$(LDFLAGS)" -o $$OUT $(MAIN_PKG); \
	  chmod +x $$OUT; \
	done

# ===== Sound sync (runs on the Asterisk machine) =====
AGENT_ARCH      ?= amd64

.PHONY: sounds-agent
sounds-agent:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(AGENT_ARCH) go build -trimpath -ldflags "-s -w" -o $(BIN_DIR)/echopbx-sounds ./cmd/echopbx-sounds
	@echo "OK -> $(BIN_DIR)/echopbx-sounds (linux/$(AGENT_ARCH))"

# ===== Test/Lint =====
.PHONY: test
test:
	go test ./...

.PHONY: lint
lint:
	@golangci-lint run || true

# ===== Install =====
.PHONY: install
install: build
	install -d $(DESTDIR)$(INSTALL_PREFIX)/bin
	install -m 0755 $(BIN_DIR)/$(BIN_NAME) $(DESTDIR)$(INSTALL_PREFIX)/bin/$(BIN_NAME)
ifneq ("$(wildcard $(UNIT_FILE))","")
	install -d $(DESTDIR)$(SYSTEMD_DIR)
	install -m 0644 $(UNIT_FILE) $(DESTDIR)$(SYSTEMD_DIR)/echopbx-gateway.service
	@echo "Systemd unit -> $(DESTDIR)$(SYSTEMD_DIR)/echopbx-gateway.service"
endif
	@echo "Installed -> $(DESTDIR)$(INSTALL_PREFIX)/bin/$(BIN_NAME)"

# ===== Clean =====
.PHONY: clean
clean:
	rm -rf $(BUILD_DIR)

# ===== Info =====
.PHONY: version
version:
	@echo Version: $(VERSION)
	@echo Commit:  $(COMMIT)
	@echo Date:    $(DATE)
