package cmd

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeMP4(t *testing.T, size int) string {
	t.Helper()
	b := make([]byte, size)
	binary.BigEndian.PutUint32(b[0:4], 24)
	copy(b[4:8], "ftyp")
	copy(b[8:12], "isom")
	copy(b[16:20], "avc1")
	p := filepath.Join(t.TempDir(), "cover.mp4")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A cover may be a short MP4/WebM; only its container and byte size are checked
// locally. Icons and screenshots stay images, so the same file is refused there by
// the image decode.
func TestLoadAndValidateImageCoverVideo(t *testing.T) {
	small := writeMP4(t, 3*1024*1024)

	data, info, err := loadAndValidateImage(kindCover, small)
	if err != nil {
		t.Fatalf("cover video refused: %v", err)
	}
	if info.MimeType != "video/mp4" || !info.IsVideo() || info.Width != 0 || info.Height != 0 || len(data) != 3*1024*1024 {
		t.Errorf("info = %+v, len = %d", info, len(data))
	}

	for _, kind := range []mediaKind{kindIcon, kindScreenshot} {
		if _, _, err := loadAndValidateImage(kind, small); err == nil {
			t.Errorf("%s accepted a video", kind)
		}
	}

	// Over the cover-video cap (8.0 MiB): refused before any upload, naming that cap.
	big := writeMP4(t, 8*1024*1024+1)
	_, _, err = loadAndValidateImage(kindCover, big)
	if err == nil || !strings.Contains(err.Error(), "larger than the 8.0 MiB max for a cover video") {
		t.Fatalf("oversize cover video: err = %v", err)
	}
	// At the cap exactly: accepted.
	if _, _, err := loadAndValidateImage(kindCover, writeMP4(t, 8*1024*1024)); err != nil {
		t.Fatalf("cover video at the cap refused: %v", err)
	}
}
