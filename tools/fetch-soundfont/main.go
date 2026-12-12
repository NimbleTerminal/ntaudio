// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Command fetch-soundfont downloads and SHA-256-verifies open piano SoundFonts
// into testdata/soundfonts/ without committing binary sample banks to git.
package main

import (
	"archive/tar"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// defaultMaxArchiveBytes caps downloaded compressed archives (512 MiB).
	defaultMaxArchiveBytes int64 = 512 << 20
	// defaultMaxSF2Bytes caps extracted uncompressed .sf2 files (2 GiB; Salamander V3 is ~1.27 GB).
	defaultMaxSF2Bytes int64 = 2 << 30
	// defaultIdleReadTimeout aborts stalled downloads if zero bytes arrive for 60s,
	// without penalizing large archives over slow-but-steady connections.
	defaultIdleReadTimeout = 60 * time.Second
)

type fontSpec struct {
	Key           string
	Name          string
	License       string
	URL           string
	ArchiveName   string
	ArchiveSHA256 string // 64-char hex digest verified BEFORE passing archive to unpacker
	SF2RelPath    string
	SF2Filename   string
	SF2SHA256     string // 64-char hex digest of extracted .sf2 (when known)
}

var catalog = map[string]fontSpec{
	"small": {
		Key:           "small",
		Name:          "FreePats Upright Piano KW (Compact 9 MiB)",
		License:       "CC0-1.0 (Public Domain)",
		URL:           "https://freepats.zenvoid.org/Piano/UprightPianoKW/UprightPianoKW-small-SF2-20190703.7z",
		ArchiveName:   "UprightPianoKW-small-SF2-20190703.7z",
		ArchiveSHA256: "3bd025e7c2ffa9e6f3f99215ce383c9cebbac991cfbf9be1453cdb4328ec3492",
		SF2RelPath:    "UprightPianoKW-small-SF2-20190703/UprightPianoKW-small-20190703.sf2",
		SF2Filename:   "UprightPianoKW-small-20190703.sf2",
		SF2SHA256:     "cf2a98eb38a32c4954b4b6e2caae4112d62dd8e892eceefdd7942b0e7d01ac2f",
	},
	"upright": {
		Key:           "upright",
		Name:          "FreePats Upright Piano KW (Stereo 55 MiB)",
		License:       "CC0-1.0 (Public Domain)",
		URL:           "https://freepats.zenvoid.org/Piano/UprightPianoKW/UprightPianoKW-SF2-20220221.7z",
		ArchiveName:   "UprightPianoKW-SF2-20220221.7z",
		ArchiveSHA256: "17c084c6e4205233dc49b34e4bc44a9b2d7c7a2c02b04729ecda77079b07c826",
		SF2RelPath:    "UprightPianoKW-SF2-20220221/UprightPianoKW-20220221.sf2",
		SF2Filename:   "UprightPianoKW-20220221.sf2",
		SF2SHA256:     "d9f5157720963671906727ca2e12b3293fd822c831bb0de477dd1c5f3ad37108",
	},
	"ydp": {
		Key:           "ydp",
		Name:          "FreePats YDP Grand Piano (36 MiB .tar.bz2, pure-Go extractable)",
		License:       "CC-BY-3.0 (Roberto Gordo Saez)",
		URL:           "https://freepats.zenvoid.org/Piano/YDP-GrandPiano/YDP-GrandPiano-SF2-20160804.tar.bz2",
		ArchiveName:   "YDP-GrandPiano-SF2-20160804.tar.bz2",
		ArchiveSHA256: "d243dc3e182a60df2a16e92828c1821cf3eb5748b45e2e2bdcfa9cf7af056026",
		SF2RelPath:    "YDP-GrandPiano-SF2-20160804/YDP-GrandPiano-20160804.sf2",
		SF2Filename:   "YDP-GrandPiano-20160804.sf2",
		SF2SHA256:     "8757076aecf80abdad1e8f8f6168370399b06f94481796986e6e75ceca09ad21",
	},
	"salamander": {
		Key:           "salamander",
		Name:          "Salamander Grand Piano V3 (Yamaha C5, ~296 MiB .tar.xz)",
		License:       "CC-BY-3.0 (Alexander Holm; SF2 by Roberto Gordo Saez)",
		URL:           "https://freepats.zenvoid.org/Piano/SalamanderGrandPiano/SalamanderGrandPiano-SF2-V3+20200602.tar.xz",
		ArchiveName:   "SalamanderGrandPiano-SF2-V3+20200602.tar.xz",
		ArchiveSHA256: "15edb061d7ba60d58332f72dba8f8ce40988048cc703f935e6320f37d650e213",
		SF2RelPath:    "SalamanderGrandPiano-SF2-V3+20200602/SalamanderGrandPiano-V3+20200602.sf2",
		SF2Filename:   "SalamanderGrandPiano-V3+20200602.sf2",
	},
}

func main() {
	if err := run(os.Args[1:], catalog, newHTTPClient(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "fetch-soundfont: %v\n", err)
		os.Exit(1)
	}
}

func newHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return &http.Client{Transport: transport}
}

func run(args []string, cat map[string]fontSpec, client *http.Client, stdout io.Writer) error {
	fs := flag.NewFlagSet("fetch-soundfont", flag.ContinueOnError)
	fontKey := fs.String("font", "small", "SoundFont key to fetch: small | upright | ydp | salamander")
	outDir := fs.String("dir", "testdata/soundfonts", "Destination directory for extracted .sf2")
	listOnly := fs.Bool("list", false, "List supported SoundFonts and licenses")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if *listOnly {
		for _, k := range []string{"small", "upright", "ydp", "salamander"} {
			sp, ok := cat[k]
			if !ok {
				continue
			}
			fmt.Fprintf(stdout, "%-12s %s [%s]\n  URL: %s\n  Archive SHA-256: %s\n",
				sp.Key, sp.Name, sp.License, sp.URL, sp.ArchiveSHA256)
			if sp.SF2SHA256 != "" {
				fmt.Fprintf(stdout, "  SF2 SHA-256:     %s\n", sp.SF2SHA256)
			}
		}
		return nil
	}

	sp, ok := cat[strings.ToLower(*fontKey)]
	if !ok {
		return fmt.Errorf("unknown --font %q (choose small, upright, ydp, or salamander)", *fontKey)
	}
	if err := validateHex64("ArchiveSHA256", sp.ArchiveSHA256, true); err != nil {
		return fmt.Errorf("invalid catalog for %s: %w", sp.Key, err)
	}
	if err := validateHex64("SF2SHA256", sp.SF2SHA256, false); err != nil {
		return fmt.Errorf("invalid catalog for %s: %w", sp.Key, err)
	}

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", *outDir, err)
	}
	destPath := filepath.Join(*outDir, sp.SF2Filename)
	if verifyCachedSF2(destPath, sp) {
		fmt.Fprintf(stdout, "already present and verified: %s\n", destPath)
		return nil
	}

	tmpDir, err := os.MkdirTemp(*outDir, ".fetch-*")
	if err != nil {
		return fmt.Errorf("mkdirtemp: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	archivePath := filepath.Join(tmpDir, sp.ArchiveName)
	fmt.Fprintf(stdout, "downloading %s (%s)\n  from %s ...\n", sp.Name, sp.License, sp.URL)
	if err := downloadFile(client, sp.URL, archivePath, defaultMaxArchiveBytes, defaultIdleReadTimeout); err != nil {
		return fmt.Errorf("download failed: %w", err)
	}

	// Verify archive SHA-256 BEFORE passing downloaded bytes to any unpacker!
	gotArchiveSum, err := hashFileSHA256(archivePath)
	if err != nil {
		return fmt.Errorf("hash archive: %w", err)
	}
	if !strings.EqualFold(gotArchiveSum, sp.ArchiveSHA256) {
		return fmt.Errorf("archive SHA-256 mismatch for %s:\n  got  %s\n  want %s",
			sp.ArchiveName, gotArchiveSum, sp.ArchiveSHA256)
	}

	extractedPath := filepath.Join(tmpDir, "out.sf2")
	if err := extractArchive(archivePath, sp, tmpDir, extractedPath, defaultMaxSF2Bytes); err != nil {
		return fmt.Errorf("extract failed: %w", err)
	}

	est, err := os.Stat(extractedPath)
	if err != nil {
		return fmt.Errorf("stat extracted sf2: %w", err)
	}
	if est.Size() > defaultMaxSF2Bytes {
		return fmt.Errorf("extracted sf2 size %d exceeds limit %d", est.Size(), defaultMaxSF2Bytes)
	}

	gotSum, err := hashFileSHA256(extractedPath)
	if err != nil {
		return fmt.Errorf("hash extracted sf2: %w", err)
	}
	if sp.SF2SHA256 != "" && !strings.EqualFold(gotSum, sp.SF2SHA256) {
		return fmt.Errorf("SHA-256 mismatch for %s:\n  got  %s\n  want %s", sp.SF2Filename, gotSum, sp.SF2SHA256)
	}
	var tmpSidecar string
	if sp.SF2SHA256 == "" {
		sidecar := fmt.Sprintf("%s %s\n", strings.ToLower(sp.ArchiveSHA256), strings.ToLower(gotSum))
		tmpSidecar = filepath.Join(tmpDir, "out.sf2.sha256")
		if err := os.WriteFile(tmpSidecar, []byte(sidecar), 0o644); err != nil {
			return fmt.Errorf("stage sha256 sidecar: %w", err)
		}
	}
	if err := os.Rename(extractedPath, destPath); err != nil {
		return fmt.Errorf("move to %s: %w", destPath, err)
	}
	if tmpSidecar != "" {
		sidecarDest := destPath + ".sha256"
		if err := os.Rename(tmpSidecar, sidecarDest); err != nil {
			return fmt.Errorf("write sha256 sidecar %s: %w", sidecarDest, err)
		}
	}
	fmt.Fprintf(stdout, "ready: %s (archive SHA-256 verified, sf2 SHA-256 %s, %s)\n", destPath, gotSum, sp.License)
	return nil
}

func validateHex64(field, digest string, required bool) error {
	if digest == "" {
		if required {
			return fmt.Errorf("missing required %s", field)
		}
		return nil
	}
	if len(digest) != 64 {
		return fmt.Errorf("%s length %d != 64", field, len(digest))
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return fmt.Errorf("%s invalid hex: %w", field, err)
	}
	return nil
}

func downloadFile(client *http.Client, url, dst string, maxBytes int64, idleTimeout time.Duration) error {
	if client == nil {
		client = newHTTPClient()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	if resp.ContentLength > maxBytes {
		return fmt.Errorf("content length %d exceeds limit %d", resp.ContentLength, maxBytes)
	}

	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	ir := newIdleTimeoutReader(resp.Body, idleTimeout, cancel)
	defer ir.Stop()

	written, copyErr := io.Copy(f, io.LimitReader(ir, maxBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		if ir.TimedOut() {
			return fmt.Errorf("download stalled for %s", idleTimeout)
		}
		return copyErr
	}
	if written > maxBytes {
		return fmt.Errorf("archive exceeds size limit %d bytes", maxBytes)
	}
	return closeErr
}

type idleTimeoutReader struct {
	r        io.Reader
	timeout  time.Duration
	cancel   context.CancelFunc
	timer    *time.Timer
	timedOut atomic.Bool
}

func newIdleTimeoutReader(r io.Reader, timeout time.Duration, cancel context.CancelFunc) *idleTimeoutReader {
	ir := &idleTimeoutReader{
		r:       r,
		timeout: timeout,
		cancel:  cancel,
	}
	ir.timer = time.AfterFunc(timeout, func() {
		ir.timedOut.Store(true)
		cancel()
	})
	return ir
}

func (ir *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 {
		ir.timer.Reset(ir.timeout)
	}
	return n, err
}

func (ir *idleTimeoutReader) Stop() {
	if ir.timer != nil {
		ir.timer.Stop()
	}
}

func (ir *idleTimeoutReader) TimedOut() bool {
	return ir.timedOut.Load()
}

func extractArchive(archivePath string, sp fontSpec, workDir, dstSF2 string, maxSF2Bytes int64) error {
	switch {
	case strings.HasSuffix(sp.ArchiveName, ".tar"):
		return extractTarStream(archivePath, false, sp.SF2Filename, dstSF2, maxSF2Bytes)
	case strings.HasSuffix(sp.ArchiveName, ".tar.bz2"):
		return extractTarStream(archivePath, true, sp.SF2Filename, dstSF2, maxSF2Bytes)
	case strings.HasSuffix(sp.ArchiveName, ".7z"):
		bin, err := exec.LookPath("7z")
		if err != nil {
			bin, err = exec.LookPath("7zz")
		}
		if err != nil {
			return errors.New("7z or 7zz is required to unpack .7z archives (or use --font ydp for stdlib .tar.bz2)")
		}
		cmd := exec.Command(bin, "x", "-y", "-o"+workDir, archivePath)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("7z: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		return os.Rename(filepath.Join(workDir, filepath.FromSlash(sp.SF2RelPath)), dstSF2)
	case strings.HasSuffix(sp.ArchiveName, ".tar.xz"):
		cmd := exec.Command("tar", "-xJf", archivePath, "-C", workDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("tar -xJf: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		return os.Rename(filepath.Join(workDir, filepath.FromSlash(sp.SF2RelPath)), dstSF2)
	default:
		return fmt.Errorf("unsupported archive %s", sp.ArchiveName)
	}
}

func extractTarStream(archivePath string, bz2 bool, sf2BaseName, dstSF2 string, maxSF2Bytes int64) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if bz2 {
		r = bzip2.NewReader(f)
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg && filepath.Base(hdr.Name) == sf2BaseName {
			if hdr.Size > maxSF2Bytes {
				return fmt.Errorf("tar entry %s size %d exceeds limit %d", hdr.Name, hdr.Size, maxSF2Bytes)
			}
			out, err := os.Create(dstSF2)
			if err != nil {
				return err
			}
			written, copyErr := io.Copy(out, io.LimitReader(tr, maxSF2Bytes+1))
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if written > maxSF2Bytes {
				return fmt.Errorf("extracted %s exceeds limit %d", sf2BaseName, maxSF2Bytes)
			}
			return closeErr
		}
	}
	return fmt.Errorf("%s not found in %s", sf2BaseName, archivePath)
}

func verifyCachedSF2(destPath string, sp fontSpec) bool {
	if sp.SF2SHA256 != "" {
		ok, _ := verifyFileSHA256(destPath, sp.SF2SHA256)
		return ok
	}
	// Catalog entries whose SF2SHA256 is not hardcoded (e.g. salamander) record a
	// sidecar binding the verified ArchiveSHA256 to the extracted SF2 digest so
	// repeat runs verify the file on disk without re-downloading 296 MiB.
	raw, err := os.ReadFile(destPath + ".sha256")
	if err != nil {
		return false
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		return false
	}
	if !strings.EqualFold(fields[0], sp.ArchiveSHA256) {
		return false
	}
	if validateHex64("sidecar SF2SHA256", fields[1], true) != nil {
		return false
	}
	ok, _ := verifyFileSHA256(destPath, fields[1])
	return ok
}

func verifyFileSHA256(path, expected string) (bool, error) {
	// Never claim an existing file is verified without an expected 64-char SHA-256 digest!
	if expected == "" {
		return false, nil
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Size() == 0 {
		return false, err
	}
	got, err := hashFileSHA256(path)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(got, expected), nil
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
