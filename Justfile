# Unified build interface: just build / test / test-live / package / artifact.
# All build artifacts land in ./build-out/ (gitignored).

default: build

# Build the daemon and CLI into ./build-out/
build:
	go build -o build-out/ ./cmd/...

# GUI tests need the GTK4/libadwaita typelibs (python3-gi); UI smoke tests
# additionally need a display (xvfb-run works).

# Run the Go static checks (go vet, gofmt gate), the Go unit tests and the GUI test suite
test:
	go vet ./...
	@test -z "$(gofmt -l .)" || { echo "gofmt: unformatted files (fix: gofmt -w <file>)" >&2; gofmt -l . >&2; exit 1; }
	go test ./...
	cd gui && python3 -m unittest discover tests

# Live tests call a real upstream; its base URL, API key and a model id come
# from the environment and are never stored in the repository. The test
# binary alone skips every live test and still reports success when one of
# them is missing, so a missing one is an error here.
#
# Run the live tests against the upstream named by LLMGW_TEST_BASE, LLMGW_TEST_KEY and LLMGW_TEST_MODEL
test-live: build
	@test -n "${LLMGW_TEST_BASE:-}" && test -n "${LLMGW_TEST_KEY:-}" && test -n "${LLMGW_TEST_MODEL:-}" || \
		{ echo "test-live: set LLMGW_TEST_BASE, LLMGW_TEST_KEY and LLMGW_TEST_MODEL" >&2; exit 1; }
	LLMGW_LIVE=1 go test -tags live -count=1 ./test/...

# The version and the release are rendered into a transient root-level copy of
# the declaration, so its relative src paths keep resolving. Both come from
# scripts/version.sh, or from PKG_VERSION and PKG_RELEASE where there is no
# .git to ask (the Containerfile builder stage).

# Package ./build-out/ plus the dist/, prices/ and gui/ declarations into an RPM
package: build
	find gui -name __pycache__ -prune -exec rm -rf {} +
	trap 'rm -f .nfpm.rendered.yaml' EXIT; \
	version="${PKG_VERSION:-$(scripts/version.sh version)}"; \
	release="${PKG_RELEASE:-$(scripts/version.sh release)}"; \
	sed -e "s|{{"{{PKG_VERSION}}"}}|$version|" -e "s|{{"{{PKG_RELEASE}}"}}|$release|" dist/nfpm.yaml > .nfpm.rendered.yaml; \
	nfpm pkg -f .nfpm.rendered.yaml -p rpm -t build-out/

# The stage is selected explicitly: without --target podman builds the last
# stage of the Containerfile, the RPM carrier. The version and the release
# are passed as build arguments because the build context carries no .git.

# Build the RPM-carrier artifact image (a scratch image whose /rpms/ holds the built RPM)
artifact:
	podman build -f dist/Containerfile --target artifacts \
		--build-arg PKG_VERSION=$(scripts/version.sh version) \
		--build-arg PKG_RELEASE=$(scripts/version.sh release) \
		-t localhost/kleinia/kleinia-llmgw:rpm .

# Publish the artifact image ($KLN_REGISTRY contract; see scripts/push.sh)
push:
	bash scripts/push.sh

clean:
	rm -rf build-out
