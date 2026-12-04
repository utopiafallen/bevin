package agent

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// The video pipeline's constants: frames at 1 fps (the model card's
// default), ≤29 frames per unit (29 × 140 frame tokens = 4,060, half
// the 8,192 window — headroom for the document prefix). The video's
// AUDIO track rides the audio pipeline's windows as its own points
// (the user's directive: audio in a video is embedded, not dropped).
const (
	videoFPS        = 1
	videoMaxFrames  = 29
	frameJPEGMagic0 = 0xFF
	frameJPEGMagic1 = 0xD8
	frameJPEGMagic2 = 0xFF
)

// ingestVideoUnits is the VIDEO pipeline: one ffmpeg pass extracts
// frames at 1 fps (JPEGs), another transcodes the audio track to 16
// kHz mono (the audio pipeline's windows — its own points). Frame
// windows of ≤29 frames are one unit each (one unified embedding per
// window; N≤29 payloads on the unit — the seam's multi-payload
// shape). A video without an audio track simply has no audio units.
//
// ffmpegPath: the sidecar's ffmpeg ("" = system PATH search);
// ffprobe is expected beside it (the sidecar bundles both).
// Tri-state, as the audio pipeline: units; gate (undecodable);
// err (transient).
func ingestVideoUnits(ctx context.Context, ffmpegPath, p string) ([]IndexedUnit, bool, error) {
	if ffmpegPath == "" {
		ffmpegPath = findSystemFFmpeg()
	}
	if ffmpegPath == "" {
		return nil, false, fmt.Errorf("video: ffmpeg not configured (the ffmpeg sidecar provides it)")
	}
	frameDir, err := os.MkdirTemp("", "bevin-frames-*")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(frameDir)
	// Pass 1: frames at 1 fps (the fps filter resamples the source
	// rate; one JPEG per second of the timeline).
	framePattern := filepath.Join(frameDir, "frame_%05d.jpg")
	cmd := exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-y",
		"-i", p, "-vf", "fps="+strconv.Itoa(videoFPS), "-q:v", "3", framePattern)
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Printf("video ingest %s: frame extraction failed: %v", p, firstLine(string(out)))
		return nil, true, nil
	}
	var units []IndexedUnit
	// Pass 2: the audio track (the audio pipeline's 16 kHz mono
	// transcode). A missing audio stream is not an error: ffmpeg
	// refuses the audio-only output for a picture-only file, so the
	// stream is probed first (ffprobe, beside ffmpeg) and the
	// transcode runs only when the stream exists.
	hasAudio := true
	if pp := ffprobePath(ffmpegPath); pp != "" {
		out, perr := exec.CommandContext(ctx, pp, "-v", "error",
			"-select_streams", "a", "-show_entries", "stream=index",
			"-of", "csv=p=0", p).CombinedOutput()
		if perr == nil {
			hasAudio = strings.TrimSpace(string(out)) != ""
		}
	}
	if hasAudio {
		audioWav := filepath.Join(frameDir, "audio.wav")
		cmd = exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-y",
			"-i", p, "-ac", "1", "-ar", strconv.Itoa(audioRateHz), "-f", "wav", audioWav)
		if out, err := cmd.CombinedOutput(); err != nil {
			if strings.Contains(string(out), "does not contain any stream") {
				hasAudio = false // no ffprobe (system ffmpeg): the refusal
				// IS the answer
			} else {
				log.Printf("video ingest %s: audio transcode failed: %v", p, firstLine(string(out)))
				return nil, true, nil
			}
		}
		if hasAudio {
			wavBytes, rerr := os.ReadFile(audioWav)
			if rerr == nil {
				if pcm, perr := parseMono16WAV(wavBytes); perr == nil {
					dur := float64(len(pcm)) / audioBytesPerSec
					for _, r := range audioWindowRanges(dur) {
						s := int(r[0]) * audioBytesPerSec
						e := int(r[1]) * audioBytesPerSec
						if e > len(pcm) {
							e = len(pcm)
						}
						if e <= s {
							continue
						}
						window := make([]byte, 44+e-s)
						copy(window, wavHeader(e-s))
						copy(window[44:], pcm[s:e])
						units = append(units, IndexedUnit{
							Media:    [][]byte{window},
							Kind:     UnitAudioWindow,
							StartSec: r[0],
							EndSec:   r[1],
						})
					}
				}
				// perr (no data chunk): no audio units — not a gate
				// (the video itself is fine).
			}
		}
	}

	// Frame windows (timeline order: the numbered pattern sorts).
	entries, _ := os.ReadDir(frameDir)
	var frameFiles []string
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jpg" {
			continue
		}
		frameFiles = append(frameFiles, filepath.Join(frameDir, e.Name()))
	}
	sort.Strings(frameFiles)
	for i := 0; i < len(frameFiles); i += videoMaxFrames {
		end := i + videoMaxFrames
		if end > len(frameFiles) {
			end = len(frameFiles)
		}
		var payloads [][]byte
		valid := true
		for _, f := range frameFiles[i:end] {
			b, err := os.ReadFile(f)
			if err != nil || !isJPEG(b) {
				valid = false
				break
			}
			payloads = append(payloads, b)
		}
		if !valid || len(payloads) == 0 {
			continue // a corrupted frame batch: skip the window (the
			// audio points still cover the timeline)
		}
		units = append(units, IndexedUnit{
			Media:    payloads, // ≤29 frames — one unified embedding per window
			Kind:     UnitVideoFrames,
			StartSec: float64(i),
			EndSec:   float64(end),
		})
	}
	if len(units) == 0 {
		// Frames undecodable AND no audio: nothing to index.
		return nil, true, nil
	}
	return units, false, nil
}

// isJPEG is the frame payload's magic check (the extractor is told to
// emit JPEG; a failure must not ride into the index).
func isJPEG(b []byte) bool {
	return len(b) >= 3 && b[0] == frameJPEGMagic0 && b[1] == frameJPEGMagic1 && b[2] == frameJPEGMagic2
}

// ffprobePath locates the ffprobe beside the ffmpeg (the sidecar and
// the distro builds both bundle them together); "" when absent (the
// pipeline then falls back to the transcode-refusal heuristic).
func ffprobePath(ffmpegPath string) string {
	if ffmpegPath != "" {
		candidate := filepath.Join(filepath.Dir(ffmpegPath), "ffprobe")
		if runtime.GOOS == "windows" {
			candidate = filepath.Join(filepath.Dir(ffmpegPath), "ffprobe.exe")
		}
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
	}
	if runtime.GOOS == "windows" {
		if p, err := exec.LookPath("ffprobe.exe"); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("ffprobe"); err == nil {
		return p
	}
	return ""
}
