package cmd

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/civitai/cli/internal/appapi"
	"github.com/civitai/cli/pkg/civitai"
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

// A cover video's dimensions are measured server-side, never locally, so a
// refusal must not print the zero width/height the CLI never read: "0×0 px"
// reads as a corrupt file while the server names real dimensions.
func TestAttachRejectionAdviceForACoverVideoShowsNoDimensions(t *testing.T) {
	info := appapi.ImageInfo{MimeType: "video/mp4"}
	bad := civitai.Tag(civitai.ErrBadRequest, errors.New("cover video is 12.3s long (max 10s)"))
	got := attachRejectionAdvice(bad, kindCover, "cover.mp4", 3*1024*1024, info).Error()
	if !strings.Contains(got, "what was sent: cover.mp4 — 3.0 MiB on disk, video/mp4\n") {
		t.Errorf("advice line for a video:\n%s", got)
	}
	if strings.Contains(got, "px") {
		t.Errorf("advice for a video names pixel dimensions it never measured:\n%s", got)
	}
	// Positive control: an image still shows its measured dimensions.
	img := attachRejectionAdvice(bad, kindCover, "cover.png", 10, appapi.ImageInfo{Width: 1600, Height: 900, MimeType: "image/png"}).Error()
	if !strings.Contains(img, "1600×900 px") {
		t.Errorf("advice for an image lost its dimensions:\n%s", img)
	}
}

// The group help and set-cover's help both state the cover-video cap the local
// check enforces (8.0 MiB), so neither reads as refusing a video cover.
func TestListingHelpStatesTheCoverVideoCap(t *testing.T) {
	nodes := listingHelpNodes(t)
	want := "short " + coverVideoFormats + " video, at most " + humanBytes(int64(maxCoverVideoBytes))
	for _, name := range []string{"", "set-cover"} {
		c := nodes[name]
		if c == nil {
			t.Fatalf("no `app listing %s` command", name)
		}
		if !strings.Contains(strings.Join(strings.Fields(c.Short+" "+c.Long), " "), want) {
			t.Errorf("`app listing %s` help does not state %q", name, want)
		}
	}
}
