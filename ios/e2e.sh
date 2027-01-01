#!/usr/bin/env bash
# The app's own modules against the real thing: a private sshd on 127.0.0.1,
# this tree's devtools with its server and hosts, and stand-ins for Claude
# Code, Codex and Apple's service, all in a directory of their own that goes
# at the end. Nothing of the user's devtools or ssh is read or written.
#
#   XCODE=/Applications/Xcode-beta.app/Contents/Developer ios/e2e.sh [arguments of swift test]
#   XCODE=... ios/e2e.sh --app
#
# With --app the app itself does it, by its own screens (App/LiveCheck), in a
# simulator of its own that is deleted at the end; and the release builds, of
# which one is for a device, are looked through for what only the checks need.
# DEVICE is the kind of device (iPhone 17), DERIVED the directory of the
# builds, XCODEGEN names xcodegen, and PICTURES a directory for a picture of
# the screen after each step.
#
# Run it in the dev shell, which builds devtools. Swift comes from Xcode, the
# one chosen with xcode-select unless XCODE names another: the dev shell's
# own DEVELOPER_DIR and SDKROOT are for Go.
set -euo pipefail

# The last commit before devtools knew of a phone: the tests hold the app to
# what it says to a server and to hosts of that build.
old=59c9b4bf60b7a147aa4a81759bd3b0b838cd1fbe

app=
if [ "${1:-}" = --app ]; then
	app=1
	shift
fi

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
bin=$(mktemp -d "${TMPDIR:-/tmp}/devtools-e2e.XXXXXX")
sim=
finish() {
	[ -z "$sim" ] || { /usr/bin/xcrun simctl shutdown "$sim" >/dev/null 2>&1 || true; /usr/bin/xcrun simctl delete "$sim"; }
	rm -rf "$bin"
}
trap finish EXIT

cd "$root"
go build -o "$bin/devtools" ./cmd/devtools
go test -c -o "$bin/fakes" ./internal/ai/aitest # plays Claude Code and Codex
if git cat-file -e "$old^{commit}" 2>/dev/null; then
	mkdir "$bin/old"
	git archive "$old" | tar -x -C "$bin/old"
	go build -C "$bin/old" -buildvcs=false -o "$bin/devtools-old" ./cmd/devtools
	export DEVTOOLS_OLD=$bin/devtools-old
else
	echo "without $old in this repository nothing is tested against an older devtools" >&2
fi
export DEVTOOLS_BIN=$bin/devtools DEVTOOLS_FAKES=$bin/fakes
export DEVELOPER_DIR=${XCODE:-$(/usr/bin/xcode-select -p)}
unset SDKROOT

filter='RealDevtools|EndToEnd'
if [ -n "$app" ]; then
	filter=AppOnALiveMachine
	derived=${DERIVED:-$root/ios/DerivedData/checks}
	# Of the dev shell neither the tools nor the settings of its compiler.
	clean() { env -i HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" USER="$(id -un)" LOGNAME="$(id -un)" \
		PATH=/usr/bin:/bin:/usr/sbin:/sbin DEVELOPER_DIR="$DEVELOPER_DIR" XCODEGEN="$generator" "$@"; }
	generator=${XCODEGEN:-$(command -v xcodegen)}
	clean ios/generate.sh
	for c in Debug Release; do
		clean xcodebuild -quiet -project ios/Devtools.xcodeproj -scheme Devtools -configuration $c \
			-destination 'generic/platform=iOS Simulator' -derivedDataPath "$derived" ARCHS=arm64 build
	done
	built=$derived/Build/Products/Debug-iphonesimulator/Devtools.app

	# Nothing of the demo and the checks is in what users get. The debug
	# build has all of it, or this would find nothing for another reason.
	traces='LiveCheck|DemoChecks|DemoStage|DemoWorld|TerminalChecks|DemoTerminal|PadChecks|LockChecks|GlanceDebug'
	marks() { /usr/bin/find "$1" -type f -perm +111 -exec sh -c '/usr/bin/xcrun strings -a "$1"; /usr/bin/xcrun nm "$1" 2>/dev/null' _ {} \; | /usr/bin/grep -oE "$traces" | sort -u | tr '\n' ' '; }
	[ "$(marks "$built" | wc -w)" -eq 9 ] || { echo "the debug build has only: $(marks "$built")" >&2; exit 1; }
	left=$(marks "$derived/Build/Products/Release-iphonesimulator/Devtools.app" || true)
	[ -z "$left" ] || { echo "the release build has $left" >&2; exit 1; }

	# The same of the build for a device, which needs no team to be looked at;
	# and there no key is made or read outside the Secure Enclave, as it is in
	# the simulator, which has none.
	clean xcodebuild -quiet -project ios/Devtools.xcodeproj -scheme Devtools -configuration Release \
		-destination 'generic/platform=iOS' -derivedDataPath "$derived" CODE_SIGNING_ALLOWED=NO build
	device=$derived/Build/Products/Release-iphoneos/Devtools.app
	left=$(marks "$device" || true)
	[ -z "$left" ] || { echo "the build for a device has $left" >&2; exit 1; }
	soft() { /usr/bin/xcrun nm -u "$1" | /usr/bin/grep -cE 'CryptoKit4P256O7SigningO10PrivateKeyV(17rawRepresentation|20compactRepresentable)' || true; }
	[ "$(soft "$derived/Build/Products/Release-iphonesimulator/Devtools.app/Devtools")" -gt 0 ] || { echo "the key of the simulator is not found, so that of a device would not be" >&2; exit 1; }
	[ "$(soft "$device/Devtools")" -eq 0 ] || { echo "the build for a device can use an ssh key outside the Secure Enclave" >&2; exit 1; }
	# Nor is it there without a face: only the simulator, which may have none,
	# asks by the policy that can be passed over, and only it can lose its key
	# at will.
	unlocks() { /usr/bin/find "$1" -type f -perm +111 -exec sh -c '/usr/bin/xcrun strings -a "$1"; /usr/bin/xcrun nm "$1" 2>/dev/null' _ {} \; | /usr/bin/grep -oE "$2" | sort -u | wc -l; }
	lenient='evaluatePolicy:localizedReason:|DeviceKeysC7loseKey'
	[ "$(unlocks "$built" "$lenient")" -eq 2 ] || { echo "the leniency of the simulator is not found, so that of a device would not be" >&2; exit 1; }
	[ "$(unlocks "$device" "$lenient")" -eq 0 ] || { echo "the build for a device can open without a face" >&2; exit 1; }
	[ "$(unlocks "$device" evaluateAccessControl:)" -eq 1 ] || { echo "the build for a device does not ask the Secure Enclave" >&2; exit 1; }

	sim=$(/usr/bin/xcrun simctl create "devtools-live-$$" "${DEVICE:-iPhone 17}")
	/usr/bin/xcrun simctl bootstatus "$sim" -b >/dev/null
	for k in ApplicationAccessibilityEnabled AutomationEnabled AccessibilityEnabled; do
		/usr/bin/xcrun simctl spawn "$sim" defaults write com.apple.Accessibility $k -bool true
	done
	/usr/bin/xcrun simctl spawn "$sim" notifyutil -s com.apple.BiometricKit.enrollmentChanged 1
	/usr/bin/xcrun simctl spawn "$sim" notifyutil -p com.apple.BiometricKit.enrollmentChanged >/dev/null
	/usr/bin/xcrun simctl install "$sim" "$built"
	export DEVTOOLS_APP_SIM=$sim DEVTOOLS_APP_PICTURES=${PICTURES:-}
	DEVTOOLS_APP_ID=$(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$built/Info.plist")
	export DEVTOOLS_APP_ID
fi
/usr/bin/xcrun swift test --package-path ios/DevtoolsKit --filter "$filter" "$@"
