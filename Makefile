.PHONY: generate build test dev

generate:
	bash -c 'source scripts/lib.sh && $$GO generate ./...'

build:
	bash -c 'source scripts/lib.sh && mkdir -p bin && $$GO build -o bin/daftpunk ./cmd/daftpunk'

test:
	scripts/test.sh

dev:
	scripts/dev.sh
