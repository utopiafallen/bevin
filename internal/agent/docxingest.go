package agent

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"io"
	"strings"
)

// ingestDOCXUnits is the DOCX pipeline (OOXML = a zip of XML —
// researched: no permissive Go text-extraction parser exists —
// unioffice is commercial-licensed and nguyenthenguyen/docx is a
// replacement library whose GetContent is the raw document XML, so
// the stdlib reads the same zip/XML structure): the body text
// (word/document.xml) is one or more text units (the 8K chunker);
// the embedded images (word/media/*) are one unit each (JPEG/PNG
// magic — EMF/WMF and the rest are not embeddable). ok=false = not a
// real docx or nothing extractable (the sweep's gate).
func ingestDOCXUnits(data []byte) ([]IndexedUnit, bool) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, false
	}
	var docXML []byte
	var units []IndexedUnit
	for _, f := range zr.File {
		switch {
		case f.Name == "word/document.xml":
			rc, oerr := f.Open()
			if oerr != nil {
				continue
			}
			b, _ := io.ReadAll(rc)
			rc.Close()
			docXML = b
		case strings.HasPrefix(f.Name, "word/media/"):
			rc, oerr := f.Open()
			if oerr != nil {
				continue
			}
			b, _ := io.ReadAll(rc)
			rc.Close()
			if isJPEG(b) || isPNG(b) {
				units = append(units, IndexedUnit{
					Media:     [][]byte{b},
					Kind:      UnitImage,
					MediaMIME: imageMIME(b),
				})
			}
		}
	}
	if len(docXML) == 0 {
		return nil, false // not a docx (no document part)
	}
	for _, c := range chunkFileDoc(docxBodyText(docXML)) {
		units = append(units, IndexedUnit{
			Text: c,
			Kind: UnitTextChunk,
		})
	}
	if len(units) == 0 {
		return nil, false // an empty document
	}
	return units, true
}

// docxBodyText walks word/document.xml (the OOXML wordprocessingml
// namespace) and returns the body text: a w:p paragraph is a line,
// w:t runs are concatenated in order, w:tab a tab, w:br a newline.
func docxBodyText(docXML []byte) string {
	var b strings.Builder
	dec := xml.NewDecoder(bytes.NewReader(docXML))
	inBody := false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "body":
				inBody = true
			case "p":
				if inBody {
					b.WriteString("\n")
				}
			case "t":
				if inBody {
					var s string
					if dec.DecodeElement(&s, &t) == nil {
						b.WriteString(s)
					}
				}
			case "tab":
				if inBody {
					b.WriteString("\t")
				}
			case "br":
				if inBody {
					b.WriteString("\n")
				}
			}
		case xml.EndElement:
			if t.Name.Local == "body" {
				inBody = false
			}
		}
	}
	// Normalize: drop the leading paragraph newline, collapse blank
	// runs (three or more newlines → two).
	s := strings.TrimLeft(b.String(), "\n")
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return s
}
