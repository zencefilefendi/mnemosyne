[private]
@default:
    just --list

# build the binary at bin/mnemo
build:
    go build -o bin/mnemo ./cmd/mnemo

# build and run the cli with optional arguments (defaults to help)
[positional-arguments]
run *args="--help": build
    ./bin/mnemo "$@"

# install into GOBIN or GOPATH/bin
install:
    go install ./cmd/mnemo

# test the recorder, CLI and installed adapter callbacks
test:
    go test -race ./...
    node --test internal/adapters/runtime.test.mjs

# run Go static analysis
vet:
    go vet ./...

# staticcheck and govulncheck
lint:
    go run honnef.co/go/tools/cmd/staticcheck@latest ./...
    go run golang.org/x/vuln/cmd/govulncheck@latest ./...

# run tests and all static analysis
check: test vet lint
