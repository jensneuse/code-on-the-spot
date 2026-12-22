# make check runs what CI runs: formatting, vet, shellcheck and the tests of
# both modules.
.PHONY: check lint test build install

check: lint test build

lint:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet ./...
	cd budgetguard && go vet ./...
	shellcheck -S warning vm/startup.sh

test:
	go test ./...
	cd budgetguard && go test ./...

build:
	go build -o /dev/null .

# install signs the binary with an Apple-issued certificate when there is one.
# The Keychain knows an unsigned or self-signed program by its hash and asks
# again after every build; it knows this one by its certificate.
BIN = $(HOME)/.local/bin/spot
install:
	@mkdir -p $(dir $(BIN))
	go build -o $(BIN).new .
	@id=$$(security find-identity -v -p codesigning | awk '/Apple Development|Developer ID Application/ {print $$2; exit}'); \
	if [ -n "$$id" ]; then codesign --force --timestamp=none -i code-on-the-spot -s "$$id" $(BIN).new; \
	else echo "no Apple certificate: the Keychain asks again after every build (see README.md, Security)"; fi
	mv $(BIN).new $(BIN)
