.PHONY: check fmt test build clean check-go check-python check-js

check: check-go check-python check-js

fmt:
	gofmt -w $$(find cmd internal -name '*.go' -type f)

test:
	go test ./...

build:
	go build -o bin/paddock ./cmd/paddock

check-go:
	go vet ./...
	go test ./...

check-python:
	python3 -m compileall -q sdk/python/src

check-js:
	npm --prefix sdk/js run check

clean:
	rm -rf bin dist sdk/js/lib

