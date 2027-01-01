#!/bin/sh
# Copyright (c) 2026 Neomantra Corp.
# SPDX-License-Identifier: MIT
#
# Check that macOS accepts the ntaudio program inside signed release archives.
# Usage: scripts/verify-macos.sh ARCHIVE.tar.gz...
#
# Needs macOS and no secrets. It asks macOS itself, not the tool that signed it,
# and starts the program, since a signature can also stop one from running.
set -eu

[ "$#" -gt 0 ] || { echo "usage: $0 ARCHIVE.tar.gz..." >&2; exit 2; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for archive in "$@"; do
    rm -rf "$work/files"
    mkdir "$work/files"
    tar -xzf "$archive" -C "$work/files" --strip-components 1
    program="$work/files/ntaudio"
    codesign --verify --strict "$program"
    # Apple can take a moment to answer for a program that it has just accepted.
    try=1
    until codesign --verify --check-notarization -R=notarized "$program"; do
        [ "$try" -lt 6 ] || exit 1
        try=$((try + 1))
        sleep 10
    done
    codesign -d --entitlements - --xml "$program" >"$work/entitlements" 2>/dev/null
    grep -q com.apple.security.device.audio-input "$work/entitlements" ||
        { echo "$archive: the program may not use the microphone" >&2; exit 1; }
    "$program" --help >/dev/null 2>&1 || { echo "$archive: the program does not start" >&2; exit 1; }
    echo "macOS accepts and starts the program in $archive"
done
