#!/bin/sh
# Copyright (c) 2026 Neomantra Corp.
# SPDX-License-Identifier: MIT
#
# Sign and notarize the macOS programs inside release archives, in place.
# Usage: scripts/sign-macos.sh ARCHIVE.tar.gz...
#
# Needs macOS, Go and the MACOS_* release secrets, in the form GoReleaser takes
# them. Any failure stops the release: we do not publish unsigned programs.
set -eu

export QUILL_SIGN_P12="${MACOS_SIGN_P12:?is not set}"
export QUILL_SIGN_PASSWORD="${MACOS_SIGN_PASSWORD:?is not set}"
export QUILL_NOTARY_KEY="${MACOS_NOTARY_KEY:?is not set}"
export QUILL_NOTARY_KEY_ID="${MACOS_NOTARY_KEY_ID:?is not set}"
export QUILL_NOTARY_ISSUER="${MACOS_NOTARY_ISSUER_ID:?is not set}"
# Keep macOS metadata files out of the new archives.
export COPYFILE_DISABLE=1

[ "$#" -gt 0 ] || { echo "usage: $0 ARCHIVE.tar.gz..." >&2; exit 2; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
GOWORK=off GOFLAGS='' GOBIN="$work" go install github.com/anchore/quill/cmd/quill@v0.7.1

for archive in "$@"; do
    rm -rf "$work/files"
    mkdir "$work/files"
    tar -xzf "$archive" -C "$work/files"
    find "$work/files" -type f -perm -u+x >"$work/list"
    signed=0
    while IFS= read -r program; do
        case $(file -b "$program") in Mach-O*) ;; *) continue ;; esac
        # quill cannot replace the signature that Apple's linker adds.
        codesign --remove-signature "$program"
        "$work/quill" sign-and-notarize --entitlements scripts/macos.entitlements "$program" </dev/null
        # Ask macOS itself, not only the tool that signed it. Apple can take a
        # moment to answer for a program that it has just accepted.
        codesign --verify --strict "$program"
        try=1
        until codesign --verify --check-notarization -R=notarized "$program"; do
            [ "$try" -lt 6 ] || exit 1
            try=$((try + 1))
            sleep 10
        done
        signed=$((signed + 1))
    done <"$work/list"
    if [ "$signed" -eq 0 ]; then
        echo "no macOS program in $archive" >&2
        exit 1
    fi
    (cd "$work/files" && tar -czf "$work/signed.tar.gz" -- *)
    mv "$work/signed.tar.gz" "$archive"
    echo "signed and notarized $signed program(s) in $archive"
done
