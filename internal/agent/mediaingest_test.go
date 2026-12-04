package agent

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestAudioWindowRanges pins the audio windowing (≤300 s windows,
// 30 s overlap, the contained-tail edge dropped).
func TestAudioWindowRanges(t *testing.T) {
	check := func(dur float64, want ...[2]float64) {
		got := audioWindowRanges(dur)
		if len(got) != len(want) {
			t.Fatalf("ranges(%v) = %v, want %v", dur, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("ranges(%v)[%d] = %v, want %v", dur, i, got[i], want[i])
			}
		}
	}
	check(0)
	check(-5)
	check(100, [2]float64{0, 100})
	// Exactly one window: the would-be [270,300] tail is contained
	// in [0,300] and dropped.
	check(300, [2]float64{0, 300})
	check(310, [2]float64{0, 300}, [2]float64{270, 310})
	check(400, [2]float64{0, 300}, [2]float64{270, 400})
	check(1000, [2]float64{0, 300}, [2]float64{270, 570}, [2]float64{540, 840}, [2]float64{810, 1000})
}

// synthWAV builds a real 16 kHz mono PCM16 WAV of a 440 Hz sine (the
// integration tests' source — a file a real encoder could produce).
func synthWAV(t *testing.T, seconds int) []byte {
	t.Helper()
	samples := seconds * audioRateHz
	pcm := make([]byte, samples*2)
	for s := 0; s < samples; s++ {
		v := int16(math.Sin(2*math.Pi*440*float64(s)/audioRateHz) * 12000)
		binary.LittleEndian.PutUint16(pcm[s*2:], uint16(v))
	}
	out := make([]byte, 44+len(pcm))
	copy(out, wavHeader(len(pcm)))
	copy(out[44:], pcm)
	return out
}

// TestWAVParseRoundtrip pins the WAV parse against the canonical
// header (a synthetic file parses back to its exact PCM).
func TestWAVParseRoundtrip(t *testing.T) {
	wav := synthWAV(t, 1)
	pcm, err := parseMono16WAV(wav)
	if err != nil {
		t.Fatal(err)
	}
	if len(pcm) != audioBytesPerSec {
		t.Fatalf("pcm = %d bytes, want %d (1 s at 16 kHz mono 16-bit)", len(pcm), audioBytesPerSec)
	}
	// The data is byte-identical to what was synthesized.
	for i := range pcm {
		if pcm[i] != wav[44+i] {
			t.Fatalf("pcm[%d] = %d, want %d (roundtrip mismatch)", i, pcm[i], wav[44+i])
		}
	}
	// A non-WAVE file is rejected.
	if _, err := parseMono16WAV([]byte("not a wave file at all, really not")); err == nil {
		t.Fatal("parseMono16WAV accepted garbage")
	}
}

// TestIngestImageUnits pins the image pipeline's gate: JPEG/PNG magic
// → one UnitImage unit carrying the raw bytes; anything else → gate.
func TestIngestImageUnits(t *testing.T) {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3}
	units, ok := ingestImageUnits(jpeg)
	if !ok {
		t.Fatal("JPEG magic gated (want a unit)")
	}
	if len(units) != 1 || units[0].Kind != UnitImage || len(units[0].Media) != 1 ||
		len(units[0].Media[0]) != len(jpeg) {
		t.Fatalf("units = %+v, want one UnitImage carrying the bytes", units)
	}
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 1, 2}
	if _, ok := ingestImageUnits(png); !ok {
		t.Fatal("PNG magic gated (want a unit)")
	}
	if _, ok := ingestImageUnits([]byte("plain text pretending")); ok {
		t.Fatal("text bytes passed the image gate")
	}
	if _, ok := ingestImageUnits([]byte{0xFF, 0xD8}); ok {
		t.Fatal("a 2-byte prefix passed the image gate")
	}
}

// TestIngestAudioIntegration runs the real pipeline end to end:
// ffmpeg (system) encodes a 340 s sine to MP3, ingestAudioUnits
// transcodes + windows it — two windows, the last short, each a
// valid standalone 16 kHz mono WAV. Skipped where ffmpeg is absent
// (the production box gets the sidecar's ffmpeg at setup).
func TestIngestAudioIntegration(t *testing.T) {
	if findSystemFFmpeg() == "" {
		t.Skip("ffmpeg not on PATH")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "tone.mp3")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=340",
		"-ar", "16000", "-ac", "1", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("source encode: %v: %s", err, out)
	}
	units, gate, err := ingestAudioUnits(context.Background(), "", src)
	if err != nil {
		t.Fatal(err)
	}
	if gate {
		t.Fatalf("decodable MP3 gated: %v", units)
	}
	if len(units) != 2 {
		t.Fatalf("units = %d, want 2 windows (340 s → [0,300] [270,~340])", len(units))
	}
	// Window coordinates.
	if units[0].StartSec != 0 || units[0].EndSec != 300 {
		t.Fatalf("window0 = [%v,%v], want [0,300]", units[0].StartSec, units[0].EndSec)
	}
	if units[1].StartSec != 270 || units[1].EndSec < 335 || units[1].EndSec > 345 {
		t.Fatalf("window1 = [%v,%v], want [270,~340]", units[1].StartSec, units[1].EndSec)
	}
	// Each window is a valid standalone 16 kHz mono WAV.
	for i, u := range units {
		if u.Kind != UnitAudioWindow || len(u.Media) != 1 {
			t.Fatalf("unit %d: kind=%q media=%d, want UnitAudioWindow with one payload", i, u.Kind, len(u.Media))
		}
		pcm, err := parseMono16WAV(u.Media[0])
		if err != nil {
			t.Fatalf("unit %d: window is not a 16 kHz mono WAV: %v", i, err)
		}
		wantSec := u.EndSec - u.StartSec
		gotSec := float64(len(pcm)) / audioBytesPerSec
		if math.Abs(gotSec-wantSec) > 0.1 {
			t.Fatalf("unit %d: window PCM = %v s, want ~%v s", i, gotSec, wantSec)
		}
	}
}

// TestIngestAudioGate pins the undecodable-file path: a text file
// named .mp3 ffmpeg refuses → gate (metadata-only), not an error.
func TestIngestAudioGate(t *testing.T) {
	if findSystemFFmpeg() == "" {
		t.Skip("ffmpeg not on PATH")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "garbage.mp3")
	if err := os.WriteFile(src, []byte("this is not an audio file"), 0o644); err != nil {
		t.Fatal(err)
	}
	units, gate, err := ingestAudioUnits(context.Background(), "", src)
	if err != nil {
		t.Fatalf("err = %v, want the gate (no error)", err)
	}
	if !gate || units != nil {
		t.Fatalf("gate=%v units=%v, want the gate with no units", gate, units)
	}
}
