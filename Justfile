# Unified build interface: just build / test / package.
# All build artifacts land in ./build-out/ (gitignored).

default: build

# Package version: $PKG_VERSION when it is set (the container build has no
# .git to describe and receives the version as a build argument); otherwise
# derived from git (tag-driven; short sha until the first tag exists)
version := env("PKG_VERSION", `git describe --tags --always 2>/dev/null || echo 0.1.0`)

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

# The version is rendered into a transient root-level copy of the
# declaration, so its relative src paths keep resolving.

# Package ./build-out/ plus the dist/, prices/ and gui/ declarations into an RPM
package: build
	find gui -name __pycache__ -prune -exec rm -rf {} +
	sed "s/{{"{{PKG_VERSION}}"}}/{{version}}/" dist/nfpm.yaml > .nfpm.rendered.yaml
	nfpm pkg -f .nfpm.rendered.yaml -p rpm -t build-out/
	rm -f .nfpm.rendered.yaml

# The stage is selected explicitly: without --target podman builds the last
# stage of the Containerfile, the RPM carrier. The version is passed as a
# build argument because the build context carries no .git.

# Build the OCI runtime image (the Containerfile runtime stage: Fedora base with the RPM installed) into the local store
image:
	podman build -f dist/Containerfile --target runtime \
		--build-arg PKG_VERSION={{version}} \
		-t localhost/kleinia/kleinia-llmgw:{{version}} .

# Build the RPM-carrier artifact image (a scratch image whose /rpms/ holds the built RPM)
artifact:
	podman build -f dist/Containerfile --target artifacts \
		--build-arg PKG_VERSION={{version}} \
		-t localhost/kleinia/kleinia-llmgw:rpm .

# Publish the artifact image ($KLN_REGISTRY contract; see scripts/push.sh)
push:
	bash scripts/push.sh

clean:
	rm -rf build-out bin
