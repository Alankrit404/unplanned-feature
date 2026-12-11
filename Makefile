BINARY  := filegate
PREFIX  := $(HOME)/.local
GO      ?= go

.PHONY: all build test vet fmt install smoke clean

all: build

build:
	$(GO) build -trimpath -o $(BINARY) .

test:
	$(GO) test ./... -count=1

vet:
	$(GO) vet ./...

fmt:
	$(GO)fmt -l -w .

install: build
	install -d $(PREFIX)/bin
	install -m 0755 $(BINARY) $(PREFIX)/bin/$(BINARY)
	@echo "installed to $(PREFIX)/bin/$(BINARY)"

# Quick manual check: serve the current folder without a tunnel, then stop.
smoke:
	$(GO) run . --no-tunnel --headless --port 0 --quiet $(SMOKE_DIR)

clean:
	rm -f $(BINARY)