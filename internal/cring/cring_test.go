// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build cgo && !js

package cring

import (
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestCRingInterleavedPlanarMonoAndUnderruns(t *testing.T) {
	// 1. Interleaved stereo random-chunk round-trip across wrap boundaries
	r, err := New(256, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Free()

	const total = 50000
	rng := rand.New(rand.NewSource(42))
	inL := make([]float32, 128)
	inR := make([]float32, 128)
	outInter := make([]float32, 128*2)

	var wPos, rChecked uint64
	for rChecked < total {
		availWrite := int(r.Cap() - (wPos - r.ReadPos()))
		if availWrite > 0 && wPos < total {
			n := 1 + rng.Intn(min(availWrite, 97))
			if uint64(n) > total-wPos {
				n = int(total - wPos)
			}
			for i := 0; i < n; i++ {
				f := wPos + uint64(i)
				inL[i] = float32(f) * 0.25
				inR[i] = -float32(f) * 0.5
			}
			wPos = r.WriteStereo(wPos, inL[:n], inR[:n])
		}
		availRead := int(wPos - r.ReadPos())
		if availRead > 0 {
			m := 1 + rng.Intn(min(availRead, 89))
			got := r.ReadInterleavedForTest(outInter[:m*2])
			if int(got) != m {
				t.Fatalf("got %d frames, want %d", got, m)
			}
			for i := 0; i < m; i++ {
				f := rChecked + uint64(i)
				wantL := float32(f) * 0.25
				wantR := -float32(f) * 0.5
				if outInter[i*2] != wantL || outInter[i*2+1] != wantR {
					t.Fatalf("frame %d mismatch: got (%g,%g), want (%g,%g)",
						f, outInter[i*2], outInter[i*2+1], wantL, wantR)
				}
			}
			rChecked += uint64(m)
		}
	}
	if r.Underruns() != 0 {
		t.Fatalf("unexpected underruns: %d", r.Underruns())
	}

	// Trigger deliberate underrun on empty ring -> zero fill + underruns == 1
	for i := range outInter[:16] {
		outInter[i] = 99
	}
	got := r.ReadInterleavedForTest(outInter[:16])
	if got != 0 || r.Underruns() != 1 {
		t.Fatalf("after empty read: got=%d underruns=%d, want 0 and 1", got, r.Underruns())
	}
	for i, v := range outInter[:16] {
		if v != 0 {
			t.Fatalf("underrun tail[%d] = %g, want 0", i, v)
		}
	}

	// 2. Planar stereo reader + zero-alloc producer check
	r.Reset()
	allocs := testing.AllocsPerRun(200, func() {
		wp := r.WriteStereo(r.WritePos(), inL[:64], inR[:64])
		_ = wp
		_ = r.ReadPlanarStereoForTest(inL[:64], inR[:64])
	})
	if allocs != 0 {
		t.Fatalf("WriteStereo + ReadPlanarStereo allocs = %v, want 0", allocs)
	}

	// 3. Mono reader round-trip
	rm, err := New(128, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rm.Free()
	srcM := []float32{0.1, -0.2, 0.3, -0.4, 0.5}
	dstM := make([]float32, 8)
	rm.WriteMono(0, srcM)
	gotM := rm.ReadMonoForTest(dstM)
	if gotM != 5 || rm.Underruns() != 1 {
		t.Fatalf("mono partial read: got=%d underruns=%d, want 5 and 1", gotM, rm.Underruns())
	}
	for i := 0; i < 5; i++ {
		if math.Float32bits(dstM[i]) != math.Float32bits(srcM[i]) {
			t.Fatalf("mono[%d] = %g, want %g", i, dstM[i], srcM[i])
		}
	}
	for i := 5; i < 8; i++ {
		if dstM[i] != 0 {
			t.Fatalf("mono zero tail[%d] = %g, want 0", i, dstM[i])
		}
	}

	// 4. Capture C writer + ReadAvailable + Overruns + NaN/clamp check
	rc, err := New(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Free()
	capIn := make([]float32, 80)
	for i := range capIn {
		capIn[i] = float32(i) / 100.0
	}
	capIn[0] = float32(math.NaN())
	capIn[1] = 2.5
	capIn[2] = -3.0
	wrote := rc.WriteInterleaved(capIn)
	if wrote != 64 || rc.Overruns() != 16 {
		t.Fatalf("capture write: wrote=%d overruns=%d, want 64 and 16", wrote, rc.Overruns())
	}
	capOut := make([]float32, 80)
	readN := rc.ReadAvailable(capOut)
	if readN != 64 || rc.Underruns() != 0 {
		t.Fatalf("ReadAvailable: readN=%d underruns=%d, want 64 and 0", readN, rc.Underruns())
	}
	if capOut[0] != 0 || capOut[1] != 1.0 || capOut[2] != -1.0 {
		t.Fatalf("clamp/NaN scrub mismatch: got [%g, %g, %g], want [0, 1, -1]", capOut[0], capOut[1], capOut[2])
	}
	if emptyRead := rc.ReadAvailable(capOut); emptyRead != 0 || rc.Underruns() != 0 {
		t.Fatalf("empty ReadAvailable: got=%d underruns=%d, want 0 and 0", emptyRead, rc.Underruns())
	}

	// 5. Capture WriteInterleaved + ReadAvailable wraparound across 1ch and 2ch:
	for _, ch := range []int{1, 2} {
		rw, err := New(64, ch)
		if err != nil {
			t.Fatal(err)
		}
		const wrapFrames = 20000
		inChunk := make([]float32, 47*ch)
		outChunk := make([]float32, 41*ch)
		var written, verified uint64
		for verified < wrapFrames {
			freeF := int(rw.Cap()) - int(written-verified)
			if freeF > 0 && written < wrapFrames {
				n := min(freeF, 1+rng.Intn(47))
				if uint64(n) > wrapFrames-written {
					n = int(wrapFrames - written)
				}
				for i := 0; i < n; i++ {
					f := written + uint64(i)
					v0 := float32((int(f)%199)-99) / 100.0
					if ch == 1 {
						inChunk[i] = v0
					} else {
						inChunk[i*2] = v0
						inChunk[i*2+1] = -v0 * 0.5
					}
				}
				gotW := rw.WriteInterleaved(inChunk[:n*ch])
				if gotW != n {
					t.Fatalf("ch=%d wrap write=%d, want %d", ch, gotW, n)
				}
				written += uint64(n)
			}
			availF := int(written - verified)
			if availF > 0 {
				m := min(availF, 1+rng.Intn(41))
				gotR := rw.ReadAvailable(outChunk[:m*ch])
				if gotR != m {
					t.Fatalf("ch=%d wrap read=%d, want %d", ch, gotR, m)
				}
				for i := 0; i < m; i++ {
					f := verified + uint64(i)
					want0 := float32((int(f)%199)-99) / 100.0
					if ch == 1 {
						if math.Float32bits(outChunk[i]) != math.Float32bits(want0) {
							t.Fatalf("ch=1 frame %d: got %g, want %g", f, outChunk[i], want0)
						}
					} else {
						want1 := -want0 * 0.5
						if math.Float32bits(outChunk[i*2]) != math.Float32bits(want0) ||
							math.Float32bits(outChunk[i*2+1]) != math.Float32bits(want1) {
							t.Fatalf("ch=2 frame %d: got (%g,%g), want (%g,%g)",
								f, outChunk[i*2], outChunk[i*2+1], want0, want1)
						}
					}
				}
				verified += uint64(m)
			}
		}
		if rw.Overruns() != 0 || rw.Underruns() != 0 {
			t.Fatalf("ch=%d unexpected overruns=%d underruns=%d", ch, rw.Overruns(), rw.Underruns())
		}
		rw.Free()
	}
}

func TestConcurrentGoWriterAndCReader(t *testing.T) {
	r, err := New(4096, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Free()

	const totalFrames = 500_000
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		l := make([]float32, 128)
		ri := make([]float32, 128)
		var wPos uint64
		for wPos < totalFrames {
			avail := r.Cap() - (wPos - r.ReadPos())
			if avail < 128 {
				runtime.Gosched()
				continue
			}
			n := 128
			if totalFrames-wPos < uint64(n) {
				n = int(totalFrames - wPos)
			}
			for i := 0; i < n; i++ {
				f := wPos + uint64(i)
				l[i] = float32(f & 0xFFFF)
				ri[i] = -float32(f & 0xFFFF)
			}
			wPos = r.WriteStereo(wPos, l[:n], ri[:n])
		}
	}()

	var mismatch int64 = -1
	go func() {
		defer wg.Done()
		outL := make([]float32, 97)
		outR := make([]float32, 97)
		var readDone uint64
		for readDone < totalFrames {
			if r.WritePos() == readDone {
				runtime.Gosched()
				continue
			}
			ask := 97
			if totalFrames-readDone < uint64(ask) {
				ask = int(totalFrames - readDone)
			}
			got := r.ReadPlanarStereoForTest(outL[:ask], outR[:ask])
			for i := uint32(0); i < got; i++ {
				f := readDone + uint64(i)
				wantL := float32(f & 0xFFFF)
				wantR := -float32(f & 0xFFFF)
				if outL[i] != wantL || outR[i] != wantR {
					mismatch = int64(f)
					return
				}
			}
			readDone += uint64(got)
		}
	}()

	wg.Wait()
	if mismatch >= 0 {
		t.Fatalf("sample corruption at frame %d", mismatch)
	}
}

func TestCRingHeaderUnderThreadSanitizer(t *testing.T) {
	// Compile a C reader + Go c-archive writer under Clang ThreadSanitizer (-fsanitize=thread)
	// when clang with TSan runtime is available on the host.
	cc, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not installed; skipping C ThreadSanitizer test")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()

	// Build Go writer c-archive with -fsanitize=thread on cgo and link against C pthread consumer!
	goWriterDir := filepath.Join(tmp, "gowriter")
	if err := os.MkdirAll(goWriterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goMod := "module tsancheck\n\ngo 1.24\n"
	if err := os.WriteFile(filepath.Join(goWriterDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	hdrBytes, err := os.ReadFile(filepath.Join(wd, "ntaudio_ring.h"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goWriterDir, "ntaudio_ring.h"), hdrBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	goSrc := `package main

/*
#cgo CFLAGS: -O2 -fsanitize=thread
#cgo LDFLAGS: -fsanitize=thread
#include "ntaudio_ring.h"
*/
import "C"
import (
	"runtime"
	"unsafe"
)

//export GoTSanProduce
func GoTSanProduce(raw unsafe.Pointer, totalFrames C.uint64_t) {
	r := (*C.ntaudio_ring)(raw)
	capFrames := uint64(r.capacity)
	mask := capFrames - 1
	buf := unsafe.Slice((*float32)(unsafe.Pointer(r.buf)), int(capFrames)*2)
	var wPos uint64
	total := uint64(totalFrames)
	for wPos < total {
		rd := uint64(C.ntaudio_ring_get_read(r))
		avail := capFrames - (wPos - rd)
		if avail < 64 {
			runtime.Gosched()
			continue
		}
		chunk := uint64(64)
		if total-wPos < chunk {
			chunk = total - wPos
		}
		for i := uint64(0); i < chunk; i++ {
			f := wPos + i
			base := int(f&mask) * 2
			buf[base] = float32(f & 0x7FFF)
			buf[base+1] = -float32(f & 0x7FFF)
		}
		wPos += chunk
		C.ntaudio_ring_set_write(r, C.uint64_t(wPos))
	}
}

func main() {}
`
	if err := os.WriteFile(filepath.Join(goWriterDir, "writer.go"), []byte(goSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	archivePath := filepath.Join(tmp, "libgowriter.a")
	buildCmd := exec.Command("go", "build", "-buildmode=c-archive", "-o", archivePath, ".")
	buildCmd.Dir = goWriterDir
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=1", "GOWORK=off", "CC="+cc)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Skipf("c-archive TSan build unsupported in this environment: %v (%s)", err, string(out))
	}

	cMain := `#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include "ntaudio_ring.h"
#include "libgowriter.h"

#define TOTAL_FRAMES 250000ULL

typedef struct {
    ntaudio_ring *ring;
    int           failed;
} consumer_ctx;

static void *consumer_thread(void *arg) {
    consumer_ctx *ctx = (consumer_ctx *)arg;
    float out[96 * 2];
    uint64_t done = 0;
    while (done < TOTAL_FRAMES) {
        uint32_t ask = 96;
        if (TOTAL_FRAMES - done < ask) {
            ask = (uint32_t)(TOTAL_FRAMES - done);
        }
        uint32_t got = ntaudio_ring_read(ctx->ring, out, ask);
        for (uint32_t i = 0; i < got; i++) {
            uint64_t f = done + i;
            float wantL = (float)(f & 0x7FFF);
            float wantR = -(float)(f & 0x7FFF);
            if (out[i * 2] != wantL || out[i * 2 + 1] != wantR) {
                fprintf(stderr, "TSan consumer sample mismatch at frame %llu\n", (unsigned long long)f);
                ctx->failed = 1;
                return NULL;
            }
        }
        done += got;
    }
    return NULL;
}

int main(void) {
    ntaudio_ring *r = ntaudio_ring_alloc(1024, 2);
    if (!r) return 2;
    consumer_ctx ctx = { .ring = r, .failed = 0 };
    pthread_t th;
    if (pthread_create(&th, NULL, consumer_thread, &ctx) != 0) return 3;
    GoTSanProduce((void *)r, TOTAL_FRAMES);
    pthread_join(th, NULL);
    ntaudio_ring_free(r);
    return ctx.failed ? 1 : 0;
}
`
	cMainPath := filepath.Join(tmp, "tsan_main.c")
	if err := os.WriteFile(cMainPath, []byte(cMain), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(tmp, "tsan_runner")
	ccArgs := []string{"-O2", "-fsanitize=thread", "-I" + goWriterDir, "-I" + tmp, cMainPath, archivePath, "-lpthread", "-o", binPath}
	if runtime.GOOS == "darwin" {
		ccArgs = append(ccArgs, "-framework", "CoreFoundation", "-framework", "Security")
	}
	ccCmd := exec.Command(cc, ccArgs...)
	if out, err := ccCmd.CombinedOutput(); err != nil {
		t.Skipf("clang -fsanitize=thread link unsupported in this environment: %v (%s)", err, string(out))
	}

	runCmd := exec.Command(binPath)
	runCmd.Env = append(os.Environ(), "TSAN_OPTIONS=halt_on_error=1:second_deadlock_stack=1")
	if out, err := runCmd.CombinedOutput(); err != nil {
		t.Fatalf("ThreadSanitizer Go-writer/C-reader run failed: %v\n%s", err, string(out))
	}
}
