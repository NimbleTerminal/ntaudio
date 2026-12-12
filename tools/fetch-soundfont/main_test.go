// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build !js

package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCatalogDigestsValid64Hex(t *testing.T) {
	for k, sp := range catalog {
		if len(sp.ArchiveSHA256) != 64 {
			t.Fatalf("catalog[%q] ArchiveSHA256 length = %d (%q), want 64", k, len(sp.ArchiveSHA256), sp.ArchiveSHA256)
		}
		if _, err := hex.DecodeString(sp.ArchiveSHA256); err != nil {
			t.Fatalf("catalog[%q] invalid ArchiveSHA256 hex: %v", k, err)
		}
		if sp.SF2SHA256 == "" {
			continue
		}
		if len(sp.SF2SHA256) != 64 {
			t.Fatalf("catalog[%q] SF2SHA256 length = %d (%q), want 64", k, len(sp.SF2SHA256), sp.SF2SHA256)
		}
		if _, err := hex.DecodeString(sp.SF2SHA256); err != nil {
			t.Fatalf("catalog[%q] invalid SF2SHA256 hex: %v", k, err)
		}
	}
}

func TestVerifyFileNeverClaimsVerifiedWhenHashEmpty(t *testing.T) {
	// Pass 2 Finding 5 regression: an empty expected hash must NEVER report verified!
	dir := t.TempDir()
	p := filepath.Join(dir, "unverified.sf2")
	if err := os.WriteFile(p, []byte("non-empty bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, _ := verifyFileSHA256(p, ""); ok {
		t.Fatal("verifyFileSHA256 returned true with empty expected hash")
	}
}

func TestFailedFetchAndArchiveHashMismatchBeforeUnpackCleanUpTempDir(t *testing.T) {
	payload := []byte("untrusted archive bytes")
	wrongHash := strings.Repeat("c", 64)
	rightSum := sha256.Sum256(payload)
	rightHash := hex.EncodeToString(rightSum[:])

	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/500" {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Body:       io.NopCloser(strings.NewReader("boom")),
				}, nil
			}
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				ContentLength: int64(len(payload)),
				Body:          io.NopCloser(bytes.NewReader(payload)),
			}, nil
		}),
	}

	outDir := t.TempDir()

	// 1. HTTP 500 failure cleans up temp dir
	cat500 := map[string]fontSpec{
		"small": {
			Key:           "small",
			Name:          "Test 500",
			License:       "CC0-1.0",
			URL:           "https://soundfonts.invalid/500",
			ArchiveName:   "bad.tar.bz2",
			ArchiveSHA256: rightHash,
			SF2Filename:   "test.sf2",
			SF2SHA256:     strings.Repeat("a", 64),
		},
	}
	var out bytes.Buffer
	if err := run([]string{"--font", "small", "--dir", outDir}, cat500, mockClient, &out); err == nil {
		t.Fatal("expected HTTP 500 error")
	}

	// 2. Archive SHA-256 mismatch aborts BEFORE invoking 7z/tar and cleans up temp dir!
	catWrongArchive := map[string]fontSpec{
		"small": {
			Key:           "small",
			Name:          "Test Archive Hash Gate",
			License:       "CC0-1.0",
			URL:           "https://soundfonts.invalid/evil.7z",
			ArchiveName:   "evil.7z",
			ArchiveSHA256: wrongHash,
			SF2Filename:   "test.sf2",
		},
	}
	err := run([]string{"--font", "small", "--dir", outDir}, catWrongArchive, mockClient, &out)
	if err == nil || !strings.Contains(err.Error(), "archive SHA-256 mismatch") {
		t.Fatalf("expected archive SHA-256 mismatch before unpacker, got %v", err)
	}

	// 3. Matching archive hash + corrupt bzip2 extraction failure cleans up temp dir
	catCorruptBz2 := map[string]fontSpec{
		"ydp": {
			Key:           "ydp",
			Name:          "Corrupt Bz2",
			License:       "CC-BY-3.0",
			URL:           "https://soundfonts.invalid/ydp.tar.bz2",
			ArchiveName:   "ydp.tar.bz2",
			ArchiveSHA256: rightHash,
			SF2Filename:   "test.sf2",
			SF2SHA256:     strings.Repeat("b", 64),
		},
	}
	if err := run([]string{"--font", "ydp", "--dir", outDir}, catCorruptBz2, mockClient, &out); err == nil {
		t.Fatal("expected bzip2 extraction error")
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".fetch-") {
			t.Fatalf("leaked temporary directory %s", filepath.Join(outDir, ent.Name()))
		}
	}
}

func TestDownloadSizeCapEnforced(t *testing.T) {
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				ContentLength: -1, // chunked/unknown ContentLength -> exercises LimitReader cap!
				Body:          io.NopCloser(io.LimitReader(zeroReader{}, 4096)),
			}, nil
		}),
	}

	dst := filepath.Join(t.TempDir(), "capped.bin")
	err := downloadFile(mockClient, "https://soundfonts.invalid/big.bin", dst, 1024, defaultIdleReadTimeout)
	if err == nil || !strings.Contains(err.Error(), "exceeds size limit") {
		t.Fatalf("expected size cap error when body > maxBytes, got %v", err)
	}
}

func TestIdleReadStallTimeoutRaceFree(t *testing.T) {
	// Pass 3 Nit 3 regression: verify timer goroutine writing timedOut and reader
	// goroutine reading TimedOut() is race-free under -race.
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(ctxBlockingReader{ctx: req.Context()}),
			}, nil
		}),
	}
	dst := filepath.Join(t.TempDir(), "stalled.bin")
	err := downloadFile(mockClient, "https://soundfonts.invalid/stall.bin", dst, 4096, 15*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "download stalled") {
		t.Fatalf("expected download stalled error, got %v", err)
	}
}

type ctxBlockingReader struct {
	ctx interface{ Done() <-chan struct{} }
}

func (r ctxBlockingReader) Read(_ []byte) (int, error) {
	<-r.ctx.Done()
	return 0, io.ErrUnexpectedEOF
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestAlreadyPresentSidecarSkipsRedownloadWhenSF2HashUnpinned(t *testing.T) {
	// Pass 5 Nit 4 regression: catalog entries like salamander have a pinned
	// ArchiveSHA256 and empty SF2SHA256; repeat runs must verify against the
	// recorded sidecar digest instead of re-downloading the archive every time.
	sf2Payload := []byte("RIFF-fake-salamander-sf2-payload")
	var archiveBuf bytes.Buffer
	tw := tar.NewWriter(&archiveBuf)
	if err := tw.WriteHeader(&tar.Header{
		Name:     "SalamanderGrandPiano/SalamanderGrandPiano.sf2",
		Mode:     0o644,
		Size:     int64(len(sf2Payload)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(sf2Payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	archiveBytes := archiveBuf.Bytes()
	arcSum := sha256.Sum256(archiveBytes)
	arcHex := hex.EncodeToString(arcSum[:])

	downloads := 0
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			downloads++
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				ContentLength: int64(len(archiveBytes)),
				Body:          io.NopCloser(bytes.NewReader(archiveBytes)),
			}, nil
		}),
	}

	cat := map[string]fontSpec{
		"salamander": {
			Key:           "salamander",
			Name:          "Test Salamander",
			License:       "CC-BY-3.0",
			URL:           "https://soundfonts.invalid/salamander.tar",
			ArchiveName:   "salamander.tar",
			ArchiveSHA256: arcHex,
			SF2RelPath:    "SalamanderGrandPiano/SalamanderGrandPiano.sf2",
			SF2Filename:   "SalamanderGrandPiano.sf2",
			SF2SHA256:     "", // unpinned SF2 digest, like real salamander
		},
	}

	outDir := t.TempDir()
	var stdout bytes.Buffer

	// Run 1: downloads, verifies archive, extracts SF2, writes sidecar.
	if err := run([]string{"--font", "salamander", "--dir", outDir}, cat, mockClient, &stdout); err != nil {
		t.Fatalf("run 1 failed: %v", err)
	}
	if downloads != 1 {
		t.Fatalf("downloads after run 1 = %d, want 1", downloads)
	}

	// Run 2: verifies SF2 against sidecar without re-downloading!
	stdout.Reset()
	if err := run([]string{"--font", "salamander", "--dir", outDir}, cat, mockClient, &stdout); err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if downloads != 1 {
		t.Fatalf("downloads after run 2 = %d, want 1 (should use verified sidecar)", downloads)
	}
	if !strings.Contains(stdout.String(), "already present and verified") {
		t.Fatalf("unexpected run 2 output: %q", stdout.String())
	}

	// Corrupting the extracted SF2 on disk must invalidate the sidecar and trigger re-download!
	destSF2 := filepath.Join(outDir, "SalamanderGrandPiano.sf2")
	if err := os.WriteFile(destSF2, []byte("corrupted-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--font", "salamander", "--dir", outDir}, cat, mockClient, &stdout); err != nil {
		t.Fatalf("run 3 failed: %v", err)
	}
	if downloads != 2 {
		t.Fatalf("downloads after tampering = %d, want 2", downloads)
	}

	// Nit: if writing/moving the .sha256 sidecar fails (e.g. blocked by a non-empty directory at
	// destPath+".sha256"), run() MUST return an error instead of printing "ready" and re-downloading forever!
	failDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(failDir, "SalamanderGrandPiano.sf2.sha256", "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := run([]string{"--font", "salamander", "--dir", failDir}, cat, mockClient, &stdout); err == nil {
		t.Fatal("expected error when .sha256 sidecar cannot be written")
	}
	if strings.Contains(stdout.String(), "ready:") {
		t.Fatalf("must not print ready when sidecar write fails; got %q", stdout.String())
	}
}
