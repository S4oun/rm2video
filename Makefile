.PHONY: check lint lint-go lint-py test test-go test-py demo contracts fmt clean

OUT ?= out

## check: everything CI runs. Run before opening a PR.
check: lint test

lint: lint-go lint-py

lint-go:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	go vet ./...
	golangci-lint run ./...

lint-py:
	cd workers/ml && ruff check . && ruff format --check .

test: test-go test-py

test-go:
	go test -race ./...

test-py:
	cd workers/ml && python3 -m pytest -q

## demo: run the pipeline on the demo chapter with fake providers.
demo:
	go run ./cmd/rm2v -in testdata/demo.txt -rights own -out $(OUT)

## contracts: regenerate contracts/examples from real runs. Manga goes first:
## after a video run it would start from the saved Story Bible.
contracts:
	rm -rf .tmp-contracts
	go run ./cmd/rm2v manga -in testdata/demo.txt -rights own -out .tmp-contracts > /dev/null
	go run ./cmd/rm2v -in testdata/demo.txt -rights own -out .tmp-contracts > /dev/null
	python3 scripts/export_examples.py .tmp-contracts/projects/demo contracts/examples
	rm -rf .tmp-contracts

fmt:
	gofmt -w .
	cd workers/ml && ruff format . && ruff check --fix .

clean:
	rm -rf $(OUT) .tmp-contracts
