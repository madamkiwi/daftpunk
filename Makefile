.PHONY: generate build web test dev

generate:
	bash -c 'source scripts/lib.sh && $$GO generate ./...'

build:
	bash -c 'source scripts/lib.sh && mkdir -p bin && $$GO build -o bin/daftpunk ./cmd/daftpunk'

web:
	scripts/web.sh

test:
	scripts/test.sh

dev:
	scripts/dev.sh
