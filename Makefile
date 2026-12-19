# Callisto build & release pipeline.
#
# Common targets:
#   make build            - build a plain dev binary into ./dist
#   make package-mac      - build Callisto.app (run on macOS) + a .zip artifact
#   make package-linux    - build a Linux .tar.gz artifact (run on Linux)
#   make checksums        - write dist/SHA256SUMS over the artifacts
#   make sign             - ed25519-sign SHA256SUMS (needs CALLISTO_RELEASE_KEY)
#   make release          - package + checksums + sign for the current OS
#   make gen-release-key  - one-time: generate the maintainer signing keypair
#   make clean            - remove ./dist
#
# Notes:
#   - Fyne uses CGo, so packaging must run natively on each target OS (no plain
#     cross-compile). package-linux-cross uses fyne-cross (Docker) if you need a
#     Linux build from macOS.
#   - The fyne packaging CLI is installed locally to ./bin (pinned to the library
#     version) by the `tools` target; it is not committed.

APP        := Callisto
APP_ID     := io.pasiphae.callisto
# Absolute so `fyne package --sourceDir ./cmd/callisto` resolves it (fyne treats a
# relative --icon as relative to the source dir, not the repo root).
ICON       := $(CURDIR)/images/CALLISTO-LOGO.png
MAIN       := ./cmd/callisto
DIST       := dist
BIN        := bin

# Single source of truth for the version: internal/buildinfo.
VERSION    := $(shell sed -n 's/^const Version = "\(.*\)"/\1/p' internal/buildinfo/buildinfo.go)
GOOS       := $(shell go env GOOS)
GOARCH     := $(shell go env GOARCH)
FYNE       := $(BIN)/fyne
FYNE_VER   := v2.8.0

# Release signing key (ed25519 seed, hex). Keep the private key offline.
CALLISTO_RELEASE_KEY ?= $(HOME)/.callisto/release_ed25519.key
PUBKEY     := internal/updater/release_pubkey.ed25519

# macOS Developer ID signing + notarization (optional). Set CALLISTO_SIGN_ID to your
# "Developer ID Application: NAME (TEAMID)" identity (see `security find-identity -v -p
# codesigning`) to produce SIGNED, NOTARIZED, STAPLED release zips that launch with no
# Gatekeeper prompt. Leave empty for ad-hoc dev builds (valid signature, but the
# "unidentified developer" prompt still shows on a downloaded copy). Requires notary
# credentials stored under CALLISTO_NOTARY_PROFILE (`xcrun notarytool store-credentials`).
# Full setup + release flow: docs/macos-signing.md.
CALLISTO_SIGN_ID ?=
CALLISTO_NOTARY_PROFILE ?= callisto-notary

# Ganymede default-RPC bearer token, injected (obfuscated) into builds from the
# gitignored GANYMEDE_RPC_TOKEN.env. Absent file → empty → dev builds ship no token
# and fall back to Flashbots. OBF_CMD emits the obfuscated token (or nothing); it's
# evaluated inside recipes so a plain `make` doesn't run it.
ENV_FILE   := GANYMEDE_RPC_TOKEN.env
OBF_VAR    := github.com/pasiphae00/callisto/internal/buildsecrets.ganymedeObf
OBF_CMD    := [ -f $(ENV_FILE) ] && ( set -a; . ./$(ENV_FILE); set +a; go run ./cmd/callisto-release obf-token ) || true

# Legal files shipped inside every release artifact (the GPL requires the license to
# travel with the binary; BSD/MIT/Apache dependencies require their notices to).
LEGAL      := LICENSE NOTICE DISCLAIMER.md
THIRDPARTY := $(DIST)/THIRD-PARTY-LICENSES.txt

.PHONY: all build test vet third-party package-mac package-mac-arm package-mac-intel mac-arch \
        package-linux package-linux-cross checksums sign release gen-release-key \
        tools clean

all: build

## --- development -----------------------------------------------------------

build:
	@mkdir -p $(DIST)
	OBF=$$( $(OBF_CMD) ); go build -ldflags "-X $(OBF_VAR)=$$OBF" -o $(DIST)/callisto $(MAIN)

test:
	go test ./...

vet:
	go vet ./...

# License texts of every module linked into the binary (for the current GOOS/GOARCH).
third-party:
	@mkdir -p $(DIST)
	sh scripts/third-party-licenses.sh > $(THIRDPARTY)

## --- packaging -------------------------------------------------------------

# Install the fyne packaging CLI locally, pinned to the library version. Kept out
# of the module (its packaging-only deps aren't in our go.sum) by installing a
# standalone binary into ./bin.
tools: $(FYNE)
$(FYNE):
	GOBIN="$(CURDIR)/$(BIN)" go install fyne.io/fyne/v2/cmd/fyne@$(FYNE_VER)

# macOS: Callisto.app + a per-arch .zip. `package-mac` builds for this machine's
# arch; `package-mac-intel` cross-builds an Intel (amd64) app; `package-mac-arm`
# forces Apple-silicon (arm64). Each mac's in-app updater matches its own arch by
# filename, so a release should carry BOTH darwin-arm64 and darwin-amd64 (see the
# `release` target, which builds both on macOS). Cross-arch CGo works with the
# Xcode toolchain.
package-mac: ; @$(MAKE) mac-arch ARCH=$(GOARCH)
package-mac-arm: ; @$(MAKE) mac-arch ARCH=arm64
package-mac-intel: ; @$(MAKE) mac-arch ARCH=amd64

# mac-arch ARCH=<arm64|amd64>: build that arch and wrap it in Callisto.app. Builds
# the binary ourselves (named "callisto" so the bundle executable is clean), then
# `fyne package --exe` wraps it with the icon/plist without rebuilding.
mac-arch: tools
	@mkdir -p $(DIST)/.build-$(ARCH)
	OBF=$$( $(OBF_CMD) ); GOOS=darwin GOARCH=$(ARCH) CGO_ENABLED=1 \
		go build -ldflags "-X $(OBF_VAR)=$$OBF" -o $(DIST)/.build-$(ARCH)/callisto $(MAIN)
	rm -rf $(APP).app $(DIST)/$(APP).app
	$(FYNE) package --exe $(DIST)/.build-$(ARCH)/callisto --icon $(ICON) --name $(APP) \
		--appID $(APP_ID) --appVersion $(VERSION) --appBuild 1 --release
	@# fyne --exe writes $(APP).app in the CWD; normalize into dist/.
	mv $(APP).app $(DIST)/$(APP).app 2>/dev/null || \
		find . -maxdepth 2 -name '$(APP).app' -not -path './$(DIST)/*' -exec mv {} $(DIST)/$(APP).app \;
	rm -rf $(DIST)/.build-$(ARCH)
	@# Ship the license, notice, disclaimer and third-party licenses inside the bundle.
	GOOS=darwin GOARCH=$(ARCH) CGO_ENABLED=1 sh scripts/third-party-licenses.sh > $(THIRDPARTY)
	cp $(LEGAL) $(THIRDPARTY) $(DIST)/$(APP).app/Contents/Resources/
	@# strip any quarantine xattr so a locally built app opens cleanly.
	-xattr -cr $(DIST)/$(APP).app
	@# Code-sign the bundle. This must be the last step that touches it, before zipping.
	@# With CALLISTO_SIGN_ID set: real Developer ID signature (hardened runtime + secure
	@# timestamp) -> notarize with Apple (--wait blocks ~1-5 min) -> staple the ticket, so
	@# the download opens with no Gatekeeper prompt. stapler fails if notarization didn't
	@# actually succeed, so a bad notarization aborts the build. Without it: ad-hoc sign,
	@# which gives a valid signature (no "damaged" error on arm64) but still prompts on a
	@# downloaded copy — fine for dev builds. See docs/macos-signing.md.
	@if [ -n "$(CALLISTO_SIGN_ID)" ]; then \
		echo "==> Developer ID sign + notarize + staple ($(ARCH))"; \
		codesign --force --options runtime --timestamp --sign "$(CALLISTO_SIGN_ID)" $(DIST)/$(APP).app && \
		codesign --verify --strict --verbose=2 $(DIST)/$(APP).app && \
		ditto -c -k --keepParent $(DIST)/$(APP).app $(DIST)/.notarize-$(ARCH).zip && \
		xcrun notarytool submit $(DIST)/.notarize-$(ARCH).zip --keychain-profile "$(CALLISTO_NOTARY_PROFILE)" --wait && \
		xcrun stapler staple $(DIST)/$(APP).app && \
		rm -f $(DIST)/.notarize-$(ARCH).zip; \
	else \
		echo "==> ad-hoc sign ($(ARCH); dev build — Gatekeeper prompt still shows on download)"; \
		codesign --force --deep --sign - $(DIST)/$(APP).app; \
	fi
	cd $(DIST) && rm -f $(APP)-v$(VERSION)-darwin-$(ARCH).zip && \
		ditto -c -k --sequesterRsrc --keepParent $(APP).app $(APP)-v$(VERSION)-darwin-$(ARCH).zip
	@echo "built $(DIST)/$(APP)-v$(VERSION)-darwin-$(ARCH).zip"

# Linux: produce a tar.gz of the packaged app dir. Run on Linux.
package-linux: tools
	@mkdir -p $(DIST)
	$(FYNE) package --sourceDir $(MAIN) --icon $(ICON) --name $(APP) \
		--appID $(APP_ID) --appVersion $(VERSION) --appBuild 1 --release
	mv $(MAIN)/$(APP).tar.xz $(DIST)/ 2>/dev/null || mv $(APP).tar.xz $(DIST)/ 2>/dev/null || true
	@# Re-emit as tar.gz (stdlib-friendly for the in-app updater): unpack the
	@# fyne tar.xz and repack, or build the tree directly if already extracted.
	sh scripts/third-party-licenses.sh > $(THIRDPARTY)
	cd $(DIST) && tar -xf $(APP).tar.xz && rm -f $(APP).tar.xz && \
		mkdir -p usr/share/doc/callisto && \
		cp $(addprefix ../,$(LEGAL)) THIRD-PARTY-LICENSES.txt usr/share/doc/callisto/ && \
		tar -czf $(APP)-v$(VERSION)-linux-$(GOARCH).tar.gz usr && rm -rf usr
	@echo "built $(DIST)/$(APP)-v$(VERSION)-linux-$(GOARCH).tar.gz"

# Linux build from macOS via Docker. Requires: go install github.com/fyne-io/fyne-cross@latest
package-linux-cross:
	fyne-cross linux -arch=amd64 -app-id $(APP_ID) -icon $(ICON) -name $(APP) $(MAIN)
	@echo "see fyne-cross/dist/ for the Linux artifact"

## --- release integrity -----------------------------------------------------

# SHA-256 over every distributable artifact (zip/tar.gz) in dist/.
checksums:
	cd $(DIST) && shasum -a 256 *.zip *.tar.gz 2>/dev/null > SHA256SUMS || true
	@cat $(DIST)/SHA256SUMS 2>/dev/null || echo "no artifacts to checksum"

# One-time: generate the maintainer signing keypair. Writes the private seed to
# $(CALLISTO_RELEASE_KEY) (keep it offline) and the public key to $(PUBKEY)
# (committed and embedded into the binary).
gen-release-key:
	@mkdir -p $(dir $(CALLISTO_RELEASE_KEY))
	go run ./cmd/callisto-release genkey --out "$(CALLISTO_RELEASE_KEY)" --pub "$(PUBKEY)"

# Detached ed25519 signature over SHA256SUMS.
sign:
	go run ./cmd/callisto-release sign --key "$(CALLISTO_RELEASE_KEY)" \
		--in $(DIST)/SHA256SUMS --out $(DIST)/SHA256SUMS.sig
	@echo "wrote $(DIST)/SHA256SUMS.sig"

# Full local release for the current OS: package, checksum, sign. On macOS this
# builds BOTH mac architectures (Intel first, Apple-silicon last so the leftover
# dist/Callisto.app is native for this machine). Linux artifacts are built on Linux.
release:
	@$(MAKE) clean
	@if [ "$(GOOS)" = "darwin" ]; then \
		$(MAKE) mac-arch ARCH=amd64 && \
		$(MAKE) mac-arch ARCH=arm64; \
	else $(MAKE) package-linux; fi
	@$(MAKE) checksums
	@$(MAKE) sign
	@echo
	@echo "Release artifacts in $(DIST)/ (v$(VERSION)):"
	@ls -1 $(DIST) | sed 's/^/  /'
	@echo
	@echo "Next: gh release create v$(VERSION) with the .zip/.tar.gz, SHA256SUMS,"
	@echo "and SHA256SUMS.sig attached. See RELEASING.md."

clean:
	rm -rf $(DIST)
