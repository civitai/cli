package appapi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// mp4Head is an ISO-BMFF file start: a `ftyp` box with the given major brand and
// one compatible brand — what every MP4 begins with.
func mp4Head(major, compat string) []byte {
	b := make([]byte, 24)
	binary.BigEndian.PutUint32(b[0:4], 24)
	copy(b[4:8], "ftyp")
	copy(b[8:12], major)
	binary.BigEndian.PutUint32(b[12:16], 0x200)
	copy(b[16:20], compat)
	copy(b[20:24], "mp41")
	return append(b, make([]byte, 64)...)
}

func webmHead() []byte {
	b := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x82, 0x84}
	b = append(b, []byte("webm")...)
	return append(b, make([]byte, 64)...)
}

func TestSniffCoverVideo(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"mp4, accepted major brand", mp4Head("isom", "avc1"), "video/mp4"},
		{"mp4, accepted brand only among the compatible ones", mp4Head("XXXX", "isom"), "video/mp4"},
		{"QuickTime: ftyp, but no accepted brand", func() []byte {
			b := mp4Head("qt  ", "qt  ")
			copy(b[20:24], "qt  ")
			return b
		}(), ""},
		{"webm", webmHead(), "video/webm"},
		{"EBML without the webm doctype (Matroska)", func() []byte {
			b := webmHead()
			copy(b[8:12], "matr")
			return b
		}(), ""},
		{"png", pngBytes(t, 4, 4), ""},
		{"too short", []byte{0x1a, 0x45}, ""},
		{"empty", nil, ""},
	}
	for _, tc := range cases {
		if got := SniffCoverVideo(tc.data); got != tc.want {
			t.Errorf("%s: SniffCoverVideo = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A cover video's persist call sends its container and byte size but NO
// dimensions: zeros would be refused by the persist schema (positive ints), and
// the platform measures them from the stored file. An image still sends both.
func TestIngestAssetFullResSendsNoDimensionsForAVideo(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == ImageUploadPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "vid-key", "uploadURL": "http://" + r.Host + "/put/vid-key"})
		case strings.HasPrefix(r.URL.Path, "/put/"):
			w.WriteHeader(http.StatusOK)
		case strings.Contains(r.URL.Path, "persistAssetImage"):
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			trpcOK(w, map[string]any{"imageId": 31})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	data := mp4Head("isom", "avc1")
	id, err := New(srv.URL, "tok", "").IngestAssetFullRes(context.Background(), data, ImageInfo{MimeType: "video/mp4"})
	if err != nil || id != 31 {
		t.Fatalf("IngestAssetFullRes = %d, %v", id, err)
	}
	in, _ := body["json"].(map[string]any)
	if in["mimeType"] != "video/mp4" || in["url"] != "vid-key" || in["sizeBytes"].(float64) != float64(len(data)) {
		t.Errorf("persist body = %+v", in)
	}
	if _, ok := in["width"]; ok {
		t.Errorf("a video sent a width: %+v", in)
	}
	if _, ok := in["height"]; ok {
		t.Errorf("a video sent a height: %+v", in)
	}
}
