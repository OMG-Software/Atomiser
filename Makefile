GOOS   ?= linux
GOARCH ?= amd64

DIST := atomiser-$(GOOS)-$(GOARCH)

.PHONY: build test vet run dist packages clean

build:
	CGO_ENABLED=0 go build -trimpath -o atomiser ./cmd/atomiser

test:
	go test -race ./...

vet:
	go vet ./...

run:
	go run ./cmd/atomiser serve

# The archive lists its contents explicitly, so a stray .env, database or upload
# in the checkout can never end up in it.
dist:
	rm -rf dist/$(DIST) dist/$(DIST).tar.gz dist/$(DIST).tar.gz.sha256
	mkdir -p dist/$(DIST)/bin dist/$(DIST)/docs dist/$(DIST)/nginx
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o dist/$(DIST)/bin/atomiser ./cmd/atomiser
	cp nginx/atomiser.conf nginx/atomiser.service nginx/atomiser-worker.service dist/$(DIST)/nginx/
	cp docs/DEPLOYMENT.md dist/$(DIST)/docs/
	cp .env.example LICENSE dist/$(DIST)/
	tar -C dist --owner=0 --group=0 --sort=name -czf dist/$(DIST).tar.gz $(DIST)
	cd dist && sha256sum $(DIST).tar.gz > $(DIST).tar.gz.sha256

# The .deb and .rpm packages of the rolling release, in dist/packages.
packages:
	packaging/build.sh

clean:
	rm -rf atomiser dist
