.PHONY: check demo

check:
	test -z "$$(gofmt -l .)"
	go mod tidy -diff
	go vet ./...
	go test -race -count=1 ./...

demo:
	go run ./cmd/demo
