BUNDLE := dist/markets
IHUB_BIN ?= $(HOME)/.local/bin/ihub

.PHONY: build test vet install clean

build:
	mkdir -p $(BUNDLE)/panel
	cp manifest.json $(BUNDLE)/manifest.json
	cp icon.svg $(BUNDLE)/icon.svg
	cp -R panel/. $(BUNDLE)/panel/
	CGO_ENABLED=0 go build -ldflags "-s -w" -o $(BUNDLE)/markets .

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

install: build
	$(IHUB_BIN) plugin install --force $(CURDIR)/$(BUNDLE)

clean:
	rm -rf $(BUNDLE)
