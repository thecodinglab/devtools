#!/bin/sh
# Makes Devtools.xcodeproj from project.yml. Two at once wait for each other,
# and one with nothing to change leaves the project as it is, so that a build
# that runs meanwhile is not disturbed. XCODEGEN names the program when it is
# not on the PATH.
set -eu
cd "$(dirname "$0")"
exec lockf -k "${TMPDIR:-/tmp}/devtools-xcodegen.lock" \
	"${XCODEGEN:-xcodegen}" generate --quiet --spec project.yml --use-cache --cache-path DerivedData/xcodegen-cache
