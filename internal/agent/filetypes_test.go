package agent

import "testing"

// TestClassifyFileType is the allowlist's table test (the design log's
// MULTIMODAL INGEST): every allowlisted extension classifies to its
// media kind, case-insensitively; everything else is an asset
// (FileUnknown). The list IS the user's directive — a change to it
// is a product decision, so the table spells it out.
func TestClassifyFileType(t *testing.T) {
	text := []string{
		"notes.txt", "README.md", "GUIDE.md", "letter.doc",
		"UPPER.TXT", "Mixed.Case.Md",
	}
	image := []string{"photo.jpg", "shot.png", "PHOTO.JPG"}
	audio := []string{
		"podcast.mp3", "track.m4a", "sample.wav",
		"album.flac", "sound.ogg",
	}
	video := []string{"clip.mp4", "movie.mkv", "footage.mov", "CLIP.MP4"}
	pdf := []string{"spec.pdf", "Spec.PDF"}
	docx := []string{"report.docx", "Report.DOCX"}

	for _, name := range text {
		if got := ClassifyFileType(name); got != FileText {
			t.Errorf("ClassifyFileType(%q) = %v, want FileText", name, got)
		}
	}
	for _, name := range image {
		if got := ClassifyFileType(name); got != FileImage {
			t.Errorf("ClassifyFileType(%q) = %v, want FileImage", name, got)
		}
	}
	for _, name := range audio {
		if got := ClassifyFileType(name); got != FileAudio {
			t.Errorf("ClassifyFileType(%q) = %v, want FileAudio", name, got)
		}
	}
	for _, name := range video {
		if got := ClassifyFileType(name); got != FileVideo {
			t.Errorf("ClassifyFileType(%q) = %v, want FileVideo", name, got)
		}
	}
	for _, name := range pdf {
		if got := ClassifyFileType(name); got != FilePDF {
			t.Errorf("ClassifyFileType(%q) = %v, want FilePDF", name, got)
		}
	}
	for _, name := range docx {
		if got := ClassifyFileType(name); got != FileDOCX {
			t.Errorf("ClassifyFileType(%q) = %v, want FileDOCX", name, got)
		}
	}

	// Off the allowlist: assets (never indexed).
	assets := []string{
		"archive.zip", "sheet.xlsx", "table.csv", "deck.pptx",
		"binary.exe", "archive.tar", "notes", "noext",
		// Close misses: listed base names with the wrong extension.
		"track.wac", "sample.wave", "movie.mpg", "picture.jpeg",
		"document.docs", "clip.webm",
	}
	for _, name := range assets {
		if got := ClassifyFileType(name); got != FileUnknown {
			t.Errorf("ClassifyFileType(%q) = %v, want FileUnknown", name, got)
		}
	}
}

// TestFileTypeRowKind pins the row-kind half of the registry:
// allowlisted kinds are doc rows (indexable), FileUnknown is an
// asset row.
func TestFileTypeRowKind(t *testing.T) {
	for _, k := range []FileType{FileText, FileImage, FileAudio, FileVideo, FilePDF, FileDOCX} {
		if !k.IsDoc() {
			t.Errorf("%v: IsDoc() = false, want true", k)
		}
		if got := k.RowKind(); got != "doc" {
			t.Errorf("%v: RowKind() = %q, want \"doc\"", k, got)
		}
	}
	if FileUnknown.IsDoc() {
		t.Error("FileUnknown: IsDoc() = true, want false")
	}
	if got := FileUnknown.RowKind(); got != "asset" {
		t.Errorf("FileUnknown: RowKind() = %q, want \"asset\"", got)
	}
}
