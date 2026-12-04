package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// makeTestVideo encodes a 70 s test video with ffmpeg: a 10 fps test
// pattern (resampled to 1 fps = 70 frames) and a 440 Hz sine audio
// track — the integration tests' source.
func makeTestVideo(t *testing.T, withAudio bool) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=70:size=320x240:rate=10"}
	if withAudio {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:duration=70")
	}
	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p")
	if withAudio {
		args = append(args, "-c:a", "aac", "-shortest")
	}
	args = append(args, src)
	out, err := exec.Command("ffmpeg", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("test video encode: %v: %s", err, out)
	}
	return src
}

// TestIngestVideoIntegration runs the real pipeline: a 70 s MP4 with
// an audio track → 3 frame windows ([0,29) [29,58) [58,70)) — 70
// frames at 1 fps, ≤29 per unit — plus one audio window for the track
// (its own points). Every frame payload is a real JPEG; the audio
// window a real 16 kHz mono WAV.
func TestIngestVideoIntegration(t *testing.T) {
	if findSystemFFmpeg() == "" {
		t.Skip("ffmpeg not on PATH")
	}
	src := makeTestVideo(t, true)
	units, gate, err := ingestVideoUnits(context.Background(), "", src)
	if err != nil {
		t.Fatal(err)
	}
	if gate {
		t.Fatal("decodable MP4 gated")
	}
	var frameUnits, audioUnits int
	for i, u := range units {
		switch u.Kind {
		case UnitVideoFrames:
			frameUnits++
			if u.StartSec != float64((frameUnits-1)*videoMaxFrames) {
				t.Fatalf("frame unit %d starts at %v", frameUnits, u.StartSec)
			}
			want := int(u.EndSec - u.StartSec)
			if want > videoMaxFrames {
				want = videoMaxFrames
			}
			if len(u.Media) != want {
				t.Fatalf("frame unit %d: %d payloads, want %d (≤%d)", frameUnits, len(u.Media), want, videoMaxFrames)
			}
			for _, p := range u.Media {
				if !isJPEG(p) {
					t.Fatalf("frame unit %d: a payload is not a JPEG", frameUnits)
				}
			}
		case UnitAudioWindow:
			audioUnits++
			pcm, perr := parseMono16WAV(u.Media[0])
			if perr != nil {
				t.Fatalf("audio unit %d: not a 16 kHz mono WAV: %v", audioUnits, perr)
			}
			if len(pcm) < audioBytesPerSec {
				t.Fatalf("audio unit %d: %d PCM bytes, want ≥1 s", audioUnits, len(pcm))
			}
		default:
			t.Fatalf("unit %d: unexpected kind %q", i, u.Kind)
		}
	}
	if frameUnits != 3 {
		t.Fatalf("frame units = %d, want 3 (70 frames / 29 per window)", frameUnits)
	}
	if audioUnits != 1 {
		t.Fatalf("audio units = %d, want 1 (70 s < 300 s window)", audioUnits)
	}
}

// TestIngestVideoNoAudio pins the no-audio-track path: a video with
// only a picture stream → frame units only (the transcode's empty WAV
// is not a gate).
func TestIngestVideoNoAudio(t *testing.T) {
	if findSystemFFmpeg() == "" {
		t.Skip("ffmpeg not on PATH")
	}
	src := makeTestVideo(t, false)
	units, gate, err := ingestVideoUnits(context.Background(), "", src)
	if err != nil {
		t.Fatal(err)
	}
	if gate {
		t.Fatal("video-only MP4 gated (want frame units, no audio)")
	}
	for _, u := range units {
		if u.Kind != UnitVideoFrames {
			t.Fatalf("unit kind %q on a video without audio", u.Kind)
		}
	}
	if len(units) != 3 {
		t.Fatalf("units = %d, want 3 frame windows", len(units))
	}
}

// TestIngestVideoGate pins the undecodable path: text named .mp4 →
// gate (metadata-only), not an error.
func TestIngestVideoGate(t *testing.T) {
	if findSystemFFmpeg() == "" {
		t.Skip("ffmpeg not on PATH")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "garbage.mp4")
	if err := os.WriteFile(src, []byte("this is not a video"), 0o644); err != nil {
		t.Fatal(err)
	}
	units, gate, err := ingestVideoUnits(context.Background(), "", src)
	if err != nil {
		t.Fatalf("err = %v, want the gate (no error)", err)
	}
	if !gate || units != nil {
		t.Fatalf("gate=%v units=%v, want the gate", gate, units)
	}
}

// TestIngestVideoMissingFFmpeg pins the transient path: no ffmpeg
// anywhere → error (retry), not a gate.
func TestIngestVideoMissingFFmpeg(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no ffmpeg on PATH
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(src, []byte("whatever"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, gate, err := ingestVideoUnits(context.Background(), "", src)
	if err == nil {
		t.Fatalf("gate=%v, want the transient error (ffmpeg missing)", gate)
	}
	if gate {
		t.Fatal("ffmpeg-missing reported as a gate (want a retry)")
	}
	if !strings.Contains(err.Error(), "ffmpeg not configured") {
		t.Fatalf("err = %v, want the not-configured error", err)
	}
}
