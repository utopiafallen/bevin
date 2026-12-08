//go:build windows

package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/sandbox"
)

// fakeBaseImage writes the windows fake base image (the real one is a
// multi-hundred-MB MCR download + CIM import): the CIM-format base.json
// the real provisioner ends with (image reference + format + one layer),
// the layer's CIM file, and the scratch template's diff VHD — the three
// things the windows sandboxBaseReady checks.
func fakeBaseImage(t *testing.T, dir string) {
	t.Helper()
	baseDir := sandbox.BaseDir(dir)
	cimPath := filepath.Join(baseDir, "cim-layers", "layer1.cim")
	if err := os.MkdirAll(filepath.Dir(cimPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cimPath, []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	bi := sandboxBaseImage{
		Image:          winBaseImage + ":" + winBaseTag,
		ManifestDigest: "sha256:" + strings.Repeat("0", 64),
		Format:         baseFormatCIM,
		Layers:         []sandboxBaseLayer{{ID: "layer1", Path: filepath.Join(baseDir, "layer1"), Cim: cimPath}},
	}
	data, err := json.Marshal(bi)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "base.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	// The scratch template (sandboxBaseReady stats the diff VHD).
	tplDir := filepath.Join(baseDir, scratchTemplateDirName)
	if err := os.MkdirAll(tplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, scratchDiffVHDName), []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
}  
