// The supported-file type registry (the design log's KNOWLEDGE CLASSES
// extension — MULTIMODAL INGEST): the single source of truth for what a
// workspace file is. One extension table decides both halves of a
// file's life:
//
//   - the ROW KIND: an allowlisted extension is a "doc" row (indexable —
//     the ingest pipeline will embed it); anything else is an "asset"
//     row (stored, listable, never indexed). The extension decides at
//     classification time — not the content (the old UTF-8 gate is
//     gone: the embedder is the final content filter, and binary media
//     is precisely what the multimodal embedder wants).
//   - the PIPELINE: how the doc row gets its points (the text chunker,
//     or one of the media pipelines — image / audio / video / pdf /
//     docx).
//
// The allowlist is the user's (2026-12-04): the types the workspace
// accepts for indexing and upload. .doc is the legacy binary Word
// format — it rides the text pipeline (a content check keeps an
// unparseable binary from producing garbage points; it then simply
// stays un-ingested).
package agent

import (
	"path/filepath"
	"strings"
)

// FileType is one file's media class.
type FileType int

const (
	// FileUnknown: not on the allowlist. The file is an asset —
	// stored and listed, never indexed.
	FileUnknown FileType = iota
	// FileText: plain text documents (.txt .md) and the legacy .doc
	// (text-pipeline attempt).
	FileText
	// FileImage: a still image (one point per file).
	FileImage
	// FileAudio: an audio track (points per time window).
	FileAudio
	// FileVideo: a video file (points per frame window + the audio
	// track's windows).
	FileVideo
	// FilePDF: a PDF (text chunks per page + extracted figures).
	FilePDF
	// FileDOCX: a Word document (text chunks + embedded images).
	FileDOCX
)

func (k FileType) String() string {
	switch k {
	case FileText:
		return "text"
	case FileImage:
		return "image"
	case FileAudio:
		return "audio"
	case FileVideo:
		return "video"
	case FilePDF:
		return "pdf"
	case FileDOCX:
		return "docx"
	}
	return "unknown"
}

// fileTypeByExt is the allowlist (extension, lowercased, dot-prefixed).
var fileTypeByExt = map[string]FileType{
	".txt":  FileText,
	".md":   FileText,
	".doc":  FileText,
	".jpg":  FileImage,
	".png":  FileImage,
	".mp3":  FileAudio,
	".m4a":  FileAudio,
	".wav":  FileAudio,
	".flac": FileAudio,
	".ogg":  FileAudio,
	".mp4":  FileVideo,
	".mkv":  FileVideo,
	".mov":  FileVideo,
	".pdf":  FilePDF,
	".docx": FileDOCX,
}

// ClassifyFileType returns the file's media kind from its extension
// (case-insensitive). A missing or unlisted extension is FileUnknown
// (an asset).
func ClassifyFileType(name string) FileType {
	ext := strings.ToLower(filepath.Ext(name))
	k, ok := fileTypeByExt[ext]
	if !ok {
		return FileUnknown
	}
	return k
}

// IsDoc reports whether the kind is indexable (on the allowlist) — the
// row-kind half of the registry.
func (k FileType) IsDoc() bool { return k != FileUnknown }

// IsMedia reports whether the kind is multimedia (image / audio /
// video) — the ingest size cap's split (2026-12-04: the user raised the
// multimedia cap to 2 GB, documents stay at 20 MB): the types whose
// payload is one continuous stream the pipeline windows, not a document.
func (k FileType) IsMedia() bool {
	return k == FileImage || k == FileAudio || k == FileVideo
}

// RowKind is the P12 row's kind for the media kind: doc rows are
// indexable, everything else is an asset.
func (k FileType) RowKind() string {
	if k.IsDoc() {
		return "doc"
	}
	return "asset"
}
