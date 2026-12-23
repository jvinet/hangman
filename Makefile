SHELL := /bin/bash

BINARY := hangman
MODULE := github.com/jvinet/hangman
INSTALL_DIR := $(HOME)/.local/bin

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT)

export GOWORK := off

.DEFAULT_GOAL := help

.PHONY: help
help: ## Display this help
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z_\/-]+:.*?## / {printf "\033[36m%-20s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## Build the binary to dist/hangman
	go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY) ./cmd/$(BINARY)

.PHONY: install
install: build ## Install the client and hax's shell to ~/.local/bin (vm-dev)
	@mkdir -p $(INSTALL_DIR)
	cp dist/$(BINARY) $(INSTALL_DIR)/$(BINARY)
	cp integrations/hax/hangman-bash $(INSTALL_DIR)/hangman-bash
	@echo "Installed: $(INSTALL_DIR)/$(BINARY), $(INSTALL_DIR)/hangman-bash"

.PHONY: test
test: ## Run tests with the race detector
	go test -race ./...

.PHONY: test-systemd
test-systemd: ## Also run the sandbox tests, which start units in your systemd user manager
	HANGMAN_SYSTEMD_TESTS=1 go test -race ./...

.PHONY: test-pi
test-pi: build ## Test the Pi extension end to end in a real Pi (needs pi on PATH)
	node integrations/pi/test/run.mjs

.PHONY: test-claude-code
test-claude-code: build ## Test the Claude Code hook on the JSON Claude Code sends it (needs jq)
	bash integrations/claude-code/test/run.sh

.PHONY: test-hax
test-hax: build ## Test hax's shell, then a real hax with its mock provider (needs hax and jq)
	node integrations/hax/test/run.mjs

.PHONY: test-opencode
test-opencode: build ## Test the OpenCode plugin end to end in a real OpenCode (needs opencode on PATH)
	node integrations/opencode/test/run.mjs

.PHONY: test-maki
test-maki: build ## Test the maki plugin and its backstop end to end in a real maki (needs maki on PATH)
	node integrations/maki/test/run.mjs

.PHONY: fmt
fmt: ## Format code (gofumpt, gci, golines via golangci-lint)
	golangci-lint fmt ./...

.PHONY: lint
lint: ## Run golangci-lint
	golangci-lint run ./...

.PHONY: tidy
tidy: ## Tidy go.mod/go.sum
	go mod tidy

.PHONY: check
check: fmt lint test ## Run all checks (format, lint, test)

.PHONY: clean
clean: ## Clean build artifacts
	rm -rf dist/
