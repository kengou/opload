BIN := opload
LDFLAGS := -s -w
# The build of the command, shared by `build` and `app`. The Go module is cli/, so
# the path after -o is relative to it. cgo is needed to load 1Password's library;
# the build fails without it.
GO_BUILD = CGO_ENABLED=1 go -C cli build -trimpath -ldflags "$(LDFLAGS)"
FUZZTIME ?= 20s
UNAME ?= $(shell uname)
# The version of the app: the top one in the changelog.
VERSION = $(shell sed -n 's/^\#\# \([0-9][0-9.]*\)$$/\1/p' CHANGELOG.md | head -n 1)
# Stable code-signing identifier. Keeping this constant across rebuilds gives the
# binary a stable identity; observed with `op`: with it, 1Password did not ask
# for a fresh approval after a rebuild.
CODESIGN_ID := com.opload.cli
# Your own settings for this Mac, not in git; for example the signing identity:
#   CODESIGN_IDENTITY ?= <SHA-1 of the certificate>
# List identities with: security find-identity -v -p codesigning
# Name it by SHA-1: on macOS 27 codesign decodes a -s name with the account's
# CoreFoundation text encoding, so a name with an accent never matches.
-include local.mk
# Signing identity. 1Password appears to tie an approval to the binary's
# signing identity, so keep it stable across rebuilds. The default is an ad-hoc
# signature, with which rebuilds may prompt again.
CODESIGN_IDENTITY ?= -
# Real certificates get notarization-compatible flags (hardened runtime +
# secure timestamp); ad-hoc signatures do not support either.
ifeq ($(CODESIGN_IDENTITY),-)
CODESIGN_FLAGS :=
else
CODESIGN_FLAGS := --timestamp --options runtime
endif
# What the command, and only it, is signed with: the entitlement lets the
# hardened runtime load another team's library, and the library constraint then
# admits only 1Password's team. Never for the app.
SDK_SIGN_FLAGS := --entitlements cli/library-validation.entitlements --library-constraint cli/library-constraint.plist
# notarytool keychain profile, created once with:
#   xcrun notarytool store-credentials opload-notary \
#     --apple-id <apple-id-email> --team-id <team-id> --password <app-specific-password>
NOTARY_PROFILE ?= opload-notary

.PHONY: build sign notarize test app app-notarize app-install release app-test fuzz vet lint vuln check clean install all

all: check build

# Run every quality gate: vet, lint, vuln and tests. macOS only.
check: vet lint vuln test app-test

build:
	$(GO_BUILD) -o ../$(BIN) .
	@$(MAKE) --no-print-directory sign

# sign: re-sign with a FIXED identifier and the configured identity.
# What stays the same across rebuilds is the binary's designated requirement
# (the fixed identifier plus the signing identity), not the CDHash: the CDHash
# changes whenever the code changes. With an ad-hoc identity
# (CODESIGN_IDENTITY=-) the designated requirement is the CDHash, so it changes
# with every rebuild.
sign:
	codesign -f -s "$(CODESIGN_IDENTITY)" --identifier $(CODESIGN_ID) $(CODESIGN_FLAGS) $(SDK_SIGN_FLAGS) $(BIN)
	@echo "signed $(BIN) with identity '$(CODESIGN_IDENTITY)', identifier $(CODESIGN_ID)"

# notarize: submit the signed binary to Apple's notary service and wait for
# the verdict. Bare executables cannot be stapled (only .app/.dmg/.pkg can),
# so Gatekeeper checks the ticket online; that is sufficient for a CLI.
# One-time setup: see NOTARY_PROFILE above.
notarize: build
	ditto -c -k --keepParent $(BIN) $(BIN).zip
	xcrun notarytool submit $(BIN).zip --keychain-profile $(NOTARY_PROFILE) --wait
	rm -f $(BIN).zip

test:
	go -C cli test ./...

# app: assemble Opload.app here from scratch and sign it inside out: the
# embedded binary first under the command's identifier (so it has the same
# designated requirement as the installed command), then Sparkle, which updates the
# app, then the bundle, whose identifier comes from Info.plist. Sparkle comes without
# its XPC services: only a sandboxed app needs them. Autoupdate is named here because an
# ad-hoc signature would add a number to its name. Never `codesign --deep` for signing.
# The paths that are removed are written out: an empty variable must not widen a
# removal.
app:
	rm -rf Opload.app
	mkdir -p Opload.app/Contents/MacOS Opload.app/Contents/Helpers Opload.app/Contents/Resources \
		Opload.app/Contents/Frameworks
	cp app/Info.plist Opload.app/Contents/Info.plist
	plutil -insert CFBundleShortVersionString -string "$(VERSION)" Opload.app/Contents/Info.plist
	plutil -insert CFBundleVersion -string "$(VERSION)" Opload.app/Contents/Info.plist
	cp app/icon/Opload.icns Opload.app/Contents/Resources/Opload.icns
	cp LICENSE CHANGELOG.md Opload.app/Contents/Resources/
	app/licenses.sh >Opload.app/Contents/Resources/ThirdPartyLicenses.txt
	xcrun actool app/Assets.xcassets --compile Opload.app/Contents/Resources --platform macosx \
		--minimum-deployment-target 26.0 --warnings --errors --output-format human-readable-text
	$(GO_BUILD) -o ../Opload.app/Contents/Helpers/$(BIN) .
	swift build -c release --package-path app
	bin="$$(swift build -c release --package-path app --show-bin-path)" && \
		cp "$$bin/OploadApp" Opload.app/Contents/MacOS/OploadApp && \
		ditto "$$bin/Sparkle.framework" Opload.app/Contents/Frameworks/Sparkle.framework
	rm -rf Opload.app/Contents/Frameworks/Sparkle.framework/XPCServices \
		Opload.app/Contents/Frameworks/Sparkle.framework/Versions/B/XPCServices
	codesign -f -s "$(CODESIGN_IDENTITY)" --identifier $(CODESIGN_ID) $(CODESIGN_FLAGS) $(SDK_SIGN_FLAGS) Opload.app/Contents/Helpers/$(BIN)
	codesign -f -s "$(CODESIGN_IDENTITY)" --identifier Autoupdate $(CODESIGN_FLAGS) \
		Opload.app/Contents/Frameworks/Sparkle.framework/Versions/B/Autoupdate
	for code in Versions/B/Updater.app .; do \
		codesign -f -s "$(CODESIGN_IDENTITY)" $(CODESIGN_FLAGS) \
			Opload.app/Contents/Frameworks/Sparkle.framework/$$code || exit 1; \
	done
	codesign -f -s "$(CODESIGN_IDENTITY)" $(CODESIGN_FLAGS) Opload.app
	app/verify-bundle.sh Opload.app

# app-notarize: the same build, checked by Apple's notary service. The ticket is
# stapled to the bundle, so Gatekeeper accepts it on any Mac, offline too. This
# uploads the app to Apple. One-time setup: see NOTARY_PROFILE above. stapler fails
# when Apple refused the app; `xcrun notarytool log <id>` then names the reason.
app-notarize: app
	@if [ "$(CODESIGN_IDENTITY)" = - ]; then \
		echo "app-notarize: needs a Developer ID certificate, see docs/development.md" >&2; exit 1; \
	fi
	rm -f Opload.app.zip
	ditto -c -k --keepParent Opload.app Opload.app.zip
	xcrun notarytool submit Opload.app.zip --keychain-profile $(NOTARY_PROFILE) --wait --timeout 30m
	rm -f Opload.app.zip
	xcrun stapler staple Opload.app
	spctl --assess --type execute --verbose=2 Opload.app

# app-install: replace the copy in /Applications. The old one is removed first so
# that no stale file survives. With NOTARIZE=1 it installs the notarized build.
app-install: $(if $(NOTARIZE),app-notarize,app)
	-osascript -e 'quit app id "com.opload.app"'
	rm -rf /Applications/Opload.app
	ditto Opload.app /Applications/Opload.app
	@echo "installed /Applications/Opload.app"
	@echo "A running agent keeps the old binary until it is restarted: run 'opload agent stop'."

# release: a draft release on GitHub with the notarized app. See app/release.sh.
release:
	app/release.sh

# Swift tests of the menu bar app, the Go/Swift contract test among them.
# The two test targets one after the other: Xcode 26 would run both in one process,
# where drawing the screens holds the main actor longer than the other tests wait.
app-test:
	@if [ "$(UNAME)" = Darwin ] && command -v swift >/dev/null 2>&1; then \
		swift test --package-path app --filter '^OploadKitTests\.' && \
		swift test --package-path app --filter '^OploadAppTests\.'; \
	else \
		echo "app-test: SKIPPED (needs macOS and a Swift toolchain)"; \
	fi

# Run the escaping/sanitization fuzz targets briefly. Extend with FUZZTIME=2m etc.
fuzz:
	go -C cli test -run '^$$' -fuzz FuzzShellQuote -fuzztime $(FUZZTIME) .
	go -C cli test -run '^$$' -fuzz FuzzSanitizeEnvName -fuzztime $(FUZZTIME) .

vet:
	go -C cli vet ./...

lint:
	cd cli && golangci-lint run ./...

vuln:
	cd cli && govulncheck ./...

# Install location. ~/dotfiles/bin is what the shell profile pins as
# $OPLOAD_BIN; override with INSTALL_DIR=... if needed.
INSTALL_DIR ?= $${HOME}/dotfiles/bin

install: build
	install -m 0755 $(BIN) $(INSTALL_DIR)/$(BIN)

clean:
	rm -f $(BIN)
	rm -rf Opload.app app/.build
