#!/usr/bin/env bash
# Runs the checks inside the app (App/Demo/DemoChecks.swift), each from its
# screen, in a simulator of its own that is deleted at the end. Pass
# <screen>:<check> to run some of them, glance:checks for what is seen outside
# the app; without arguments all but `smooth`,
# which measures an optimized build.
#
#   DEVELOPER_DIR=/Applications/Xcode-beta.app/Contents/Developer ios/checks.sh
#
# XCODEGEN names xcodegen, DERIVED the directory of the build, DEVICE the
# kind of device (iPhone 17).
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

if [ $# -eq 0 ]; then
	set -- agents:answer-in-list answer:own-words answer-multi:several conversation:queue-and-stop answer:ask-lines \
		merge:merge agents:start conversation:draft answer:fold agents:lock \
		terminal:terminal-watch terminal-agent:terminal-type terminal-shell:terminal-size terminal-shell:terminal-link \
		terminal-shell:terminal-breaks terminal-shell:terminal-old terminal-shell:terminal-lock \
		agents:window-turn agents:window-place \
		agents:key-lost pair:pair-face agents:lock-asked device:questions-switch \
		approval:reason approval:other-answer reconnecting:edit-unsent composer:edit-queued new:start-again conversation:older rename:rename \
		agents-clear:silent agents:unread machines:retry merge:merge-lost pair:pair-asleep answer:deaf glance:checks
fi
derived=${DERIVED:-$PWD/DerivedData/checks}
./generate.sh
xcodebuild -quiet -project Devtools.xcodeproj -scheme Devtools -destination 'generic/platform=iOS Simulator' \
	-derivedDataPath "$derived" ARCHS=arm64 build
app=$derived/Build/Products/Debug-iphonesimulator/Devtools.app
bundle=$(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$app/Info.plist")

sim=$(xcrun simctl create "devtools-checks-$$" "${DEVICE:-iPhone 17}")
faces=
trap '[ -z "$faces" ] || kill "$faces" 2>/dev/null || true; xcrun simctl shutdown "$sim" >/dev/null 2>&1 || true; xcrun simctl delete "$sim"' EXIT
xcrun simctl bootstatus "$sim" -b >/dev/null
for k in ApplicationAccessibilityEnabled AutomationEnabled AccessibilityEnabled; do
	xcrun simctl spawn "$sim" defaults write com.apple.Accessibility $k -bool true
done
xcrun simctl install "$sim" "$app"

failed=0
for c in "$@"; do
	screen=${c%%:*} check=${c#*:}
	if [ -z "$faces" ] && [[ $check = lock || $check = pair-face ]]; then # a face, about every second
		xcrun simctl spawn "$sim" notifyutil -s com.apple.BiometricKit.enrollmentChanged 1
		xcrun simctl spawn "$sim" notifyutil -p com.apple.BiometricKit.enrollmentChanged >/dev/null
		while sleep 1; do xcrun simctl spawn "$sim" notifyutil -p com.apple.BiometricKit_Sim.pearl.match >/dev/null 2>&1 || true; done &
		faces=$!
	fi
	asked="-screen $screen -check $check"
	[ "$screen" != glance ] || asked="-glance $check" # App/Follow/GlanceDebug.swift
	[ "$check" != deaf ] || xcrun simctl privacy "$sim" revoke microphone "$bundle"
	# An app that hangs is ended after a minute.
	said=$(perl -e 'alarm 60; exec @ARGV' xcrun simctl launch --console-pty --terminate-running-process "$sim" "$bundle" \
		-demo $asked 2>&1 | grep -E '^(CHECK|AUDIT)' || true)
	echo "${said:-CHECK $check said nothing}"
	case $said in *FAILED* | "") failed=1 ;; esac
done
exit $failed
