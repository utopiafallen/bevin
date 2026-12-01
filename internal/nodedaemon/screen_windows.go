//go:build windows

package nodedaemon

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// maxCaptureBytes is the per-image hard cap (the settled 64 MiB — a pure
// safety valve; the capture is NEVER downscaled, native resolution only).
const maxCaptureBytes = 64 * 1024 * 1024

// screenSupported reports whether this build has a capture path.
func screenSupported() bool { return true }

// The GDI/user32 surface bevin uses (x/sys/windows does not wrap these —
// raw LazyDLL, pure Go, the toolhelp precedent in procs_windows.go).
var (
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	procGetDC          = user32.NewProc("GetDC")
	procReleaseDC      = user32.NewProc("ReleaseDC")
	procGetSysMetrics  = user32.NewProc("GetSystemMetrics")
	procCreateCompDC   = gdi32.NewProc("CreateCompatibleDC")
	procDeleteDC       = gdi32.NewProc("DeleteDC")
	procCreateCompBmp  = gdi32.NewProc("CreateCompatibleBitmap")
	procDeleteObject   = gdi32.NewProc("DeleteObject")
	procSelectObject   = gdi32.NewProc("SelectObject")
	procBitBlt         = gdi32.NewProc("BitBlt")
	procGetDIBits      = gdi32.NewProc("GetDIBits")
)

const (
	smCXScreen = 0
	smCYScreen = 1
	srccopy    = 0x00CC0020
	biRGB      = 0
	dibRGB     = 0
)

// bitmapInfoHeader is the DIB header for GetDIBits (32bpp).
type bitmapInfoHeader struct {
	BiSize           uint32
	BiWidth          int32
	BiHeight         int32 // negative = top-down
	BiPlanes         uint16
	BiBitCount       uint16
	BiCompression    uint32
	BiSizeImage      uint32
	BiXPelsPerMeter  int32
	BiYPelsPerMeter  int32
	BiClrUsed        uint32
	BiClrImportant   uint32
}

// captureScreen captures the PRIMARY monitor at native resolution (GDI
// BitBlt — the v1 windows path; multi-monitor is later) and returns PNG
// bytes + dimensions.
func captureScreen(ctx context.Context) ([]byte, int, int, error) {
	_ = ctx
	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return nil, 0, 0, fmt.Errorf("GetDC(0) failed")
	}
	defer procReleaseDC.Call(0, screenDC)
	w, _, _ := procGetSysMetrics.Call(smCXScreen)
	h, _, _ := procGetSysMetrics.Call(smCYScreen)
	if w == 0 || h == 0 {
		return nil, 0, 0, fmt.Errorf("unknown screen size")
	}
	memDC, _, err := procCreateCompDC.Call(screenDC)
	if memDC == 0 || err != nil {
		return nil, 0, 0, fmt.Errorf("CreateCompatibleDC: %v", err)
	}
	defer procDeleteDC.Call(memDC)
	bmp, _, err := procCreateCompBmp.Call(screenDC, w, h)
	if bmp == 0 || err != nil {
		return nil, 0, 0, fmt.Errorf("CreateCompatibleBitmap: %v", err)
	}
	defer procDeleteObject.Call(bmp)
	procSelectObject.Call(memDC, bmp)
	r, _, err := procBitBlt.Call(memDC, 0, 0, w, h, screenDC, 0, 0, srccopy)
	if r == 0 || err != nil {
		return nil, 0, 0, fmt.Errorf("BitBlt: %v", err)
	}
	bi := bitmapInfoHeader{
		BiSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		BiWidth:       int32(w),
		BiHeight:      int32(-h), // top-down DIB
		BiPlanes:      1,
		BiBitCount:    32,
		BiCompression: biRGB,
	}
	buf := make([]byte, w*h*4)
	rows, _, err := procGetDIBits.Call(memDC, bmp, 0, h, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bi)), dibRGB)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("GetDIBits: %v", err)
	}
	if rows != h {
		return nil, 0, 0, fmt.Errorf("GetDIBits returned %d rows (want %d)", rows, h)
	}
	// BGRA (top-down) → RGBA.
	wi := int(w)
	hi := int(h)
	img := image.NewRGBA(image.Rect(0, 0, wi, hi))
	for i := 0; i < wi*hi; i++ {
		j := i * 4
		img.Pix[j+0] = buf[j+2]
		img.Pix[j+1] = buf[j+1]
		img.Pix[j+2] = buf[j+0]
		img.Pix[j+3] = buf[j+3]
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, 0, 0, fmt.Errorf("png encode: %v", err)
	}
	if out.Len() > maxCaptureBytes {
		return nil, 0, 0, fmt.Errorf("capture is %d bytes — exceeds the %d byte per-image cap (the cap is the safety valve for extreme displays)", out.Len(), maxCaptureBytes)
	}
	return out.Bytes(), wi, hi, nil
}

// (x/sys/windows is still used by this package's spawn path; keep the
// import honest for the screen build.)
var _ = windows.Handle(0)
