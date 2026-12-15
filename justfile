[private]
@default:
    just --list

# build the binary at bin/atel
build:
    go build -o bin/atel ./cmd/atel

# build and run the cli with optional arguments (defaults to help)
[positional-arguments]
run *args="--help": build
    ./bin/atel "$@"

# install into GOBIN or GOPATH/bin
install:
    go install ./cmd/atel

# test the recorder, CLI and installed adapter callbacks
test:
    go test ./...
    node --test internal/adapters/runtime.test.mjs

# run Go static analysis
vet:
    go vet ./...

# run tests and static analysis
check: test vet
