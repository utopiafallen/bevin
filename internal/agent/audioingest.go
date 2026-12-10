package agent

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

// The audio pipeline's constants (the embeddinggemma-2 model card):
// audio is supplied as mono at 16 kHz; windows are ≤300 s (25
// tokens/s makes ~327 s the per-call ceiling) with 30 s of overlap
// (inside the 30–60 s band — the overlap keeps a boundary cut from
// splitting a phrase across two embeddings).
const (
	audioWindowSec   = 300.0
	audioOverlapSec  = 30.0
	audioRateHz      = 16000
	audioBytesPerSec = 2 * audioRateHz // PCM16 mono
)

// audioWindowRanges splits [0, durSec) into ≤audioWindowSec windows
// stepped by window-minus-overlap. The last window is short when the
// tail is; a window fully contained in the previous one (the exact
// multiple edge) is dropped.
func audioWindowRanges(durSec float64) [][2]float64 {
	if durSec <= 0 {
		return nil
	}
	stride := audioWindowSec - audioOverlapSec
	var out [][2]float64
	for start := 0.0; start < durSec; start += stride {
		end := start + audioWindowSec
		if end > durSec {
			end = durSec
		}
		if len(out) > 0 && out[len(out)-1][1] >= end && start >= out[len(out)-1][0] {
			break // contained in the previous window (all later are too)
		}
		out = append(out, [2]float64{start, end})
	}
	return out
}

// wavHeader is the canonical 16 kHz mono PCM16 RIFF header (the exact
// shape the model card requires — each window is repacked into it):
// "RIFF" <size> "WAVE" "fmt " <16> <PCM16 mono 16 kHz> "data" <len>.
func wavHeader(dataBytes int) []byte {
	buf := make([]byte, 44)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1) // mono
	binary.LittleEndian.PutUint32(buf[24:28], audioRateHz)
	binary.LittleEndian.PutUint32(buf[28:32], audioBytesPerSec)
	binary.LittleEndian.PutUint16(buf[32:34], 2) // block align
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	return buf
}

// parseMono16WAV walks a RIFF/WAVE file (tolerant of extra chunks)
// and returns the data chunk's PCM, validating the fmt chunk is 16 kHz
// mono 16-bit.
func parseMono16WAV(b []byte) ([]byte, error) {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, fmt.Errorf("not a RIFF/WAVE file")
	}
	fmtOK := false
	var data []byte
	i := 12
	for i+8 <= len(b) {
		id := string(b[i : i+4])
		size := int(binary.LittleEndian.Uint32(b[i+4 : i+8]))
		if i+8+size > len(b) {
			return nil, fmt.Errorf("truncated chunk %s", id)
		}
		payload := b[i+8 : i+8+size]
		switch id {
		case "fmt ":
			if len(payload) >= 16 {
				fmtOK = binary.LittleEndian.Uint16(payload[0:2]) == 1 &&
					binary.LittleEndian.Uint16(payload[2:4]) == 1 &&
					binary.LittleEndian.Uint32(payload[4:8]) == audioRateHz &&
					payload[14] == 16
			}
		case "data":
			data = append([]byte(nil), payload...)
		}
		i += 8 + size + (size & 1) // chunks are 2-byte aligned
	}
	if !fmtOK {
		return nil, fmt.Errorf("not 16 kHz mono PCM16")
	}
	if data == nil {
		return nil, fmt.Errorf("no data chunk")
	}
	return data, nil
}

// ingestAudioUnits is the AUDIO pipeline (mp3/m4a/flac/ogg/wav →
// 16 kHz mono WAV windows): one ffmpeg transcode, then the PCM is cut
// into ≤300 s windows (30 s overlap) by pure byte math at 32 KB/s —
// no per-window subprocess — each window repacked as a standalone
// WAV. A unit's coordinates (StartSec/EndSec) ride the point's
// payload.
//
// ffmpegPath: the sidecar's ffmpeg ("" = system PATH search).
// Returns the sweep's tri-state: units (points); gate=true (the file
// is not decodable audio — metadata-only, logged); err (transient,
// e.g. the sidecar is missing — retry next pass).
func ingestAudioUnits(ctx context.Context, ffmpegPath, p string) ([]IndexedUnit, bool, error) {
	if ffmpegPath == "" {
		ffmpegPath = findSystemFFmpeg()
	}
	if ffmpegPath == "" {
		return nil, false, fmt.Errorf("audio: ffmpeg not configured (the ffmpeg sidecar provides it)")
	}
	tmp, err := os.CreateTemp("", "bevin-audio-*.wav")
	if err != nil {
		return nil, false, err
	}
	tmpName := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpName)
	cmd := exec.CommandContext(ctx, ffmpegPath, "-v", "error", "-y",
		"-i", p, "-ac", "1", "-ar", strconv.Itoa(audioRateHz), "-f", "wav", tmpName)
	if out, err := cmd.CombinedOutput(); err != nil {
		// A decode failure is a property of THIS file (re-examining
		// can't fix it) — the gate, logged once at info level.
		log.Printf("audio ingest %s: not decodable: %v", p, firstLine(string(out)))
		return nil, true, nil
	}
	wav, err := os.ReadFile(tmpName)
	if err != nil {
		return nil, false, err
	}
	pcm, err := parseMono16WAV(wav)
	if err != nil {
		log.Printf("audio ingest %s: transcode produced no 16 kHz mono PCM: %v", p, err)
		return nil, true, nil
	}
	dur := float64(len(pcm)) / audioBytesPerSec
	var units []IndexedUnit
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
			Media:     [][]byte{window},
			Kind:      UnitAudioWindow,
			MediaMIME: "audio/wav",
			StartSec:  r[0],
			EndSec:    r[1],
		})
	}
	if len(units) == 0 {
		return nil, true, nil // empty audio: metadata only
	}
	return units, false, nil
}

// firstLine is the log truncation helper (ffmpeg errors are
// multi-line; the first line carries the reason).
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// findSystemFFmpeg locates a system ffmpeg on PATH (the dev-box fast
// path; the sidecar's install is the production one).
func findSystemFFmpeg() string {
	if runtime.GOOS == "windows" {
		if p, err := exec.LookPath("ffmpeg.exe"); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	return ""
}
