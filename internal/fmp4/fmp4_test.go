package fmp4

import (
	"bytes"
	"testing"
)

func TestInitVideoAndFragment(t *testing.T) {
	sps := []byte{0x67, 0x42, 0xe0, 0x1f, 0x8d, 0x68}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	init := InitVideo(1080, 2400, sps, pps)
	if !bytes.Contains(init, []byte("ftyp")) || !bytes.Contains(init, []byte("moov")) || !bytes.Contains(init, []byte("avcC")) {
		t.Fatalf("invalid video init segment")
	}
	frag := VideoFragment(1, 0, 3750, []byte{0, 0, 0, 2, 0x65, 0x88}, true)
	if !bytes.Contains(frag, []byte("moof")) || !bytes.Contains(frag, []byte("mdat")) {
		t.Fatalf("invalid video fragment")
	}
}

func TestInitAudioAndParseASC(t *testing.T) {
	// AAC-LC, 48kHz (index 3), stereo (2 ch) => 0x11 0x90
	asc := []byte{0x11, 0x90}
	sr, ch, err := ParseAACConfig(asc)
	if err != nil {
		t.Fatalf("ParseAACConfig failed: %v", err)
	}
	if sr != 48000 || ch != 2 {
		t.Fatalf("expected 48000/2, got %d/%d", sr, ch)
	}
	init := InitAudio(asc, sr, ch)
	if !bytes.Contains(init, []byte("mp4a")) || !bytes.Contains(init, []byte("esds")) {
		t.Fatalf("invalid audio init segment")
	}
	frag := AudioFragment(1, 0, [][]byte{{0xde, 0xad, 0xbe, 0xef}})
	if !bytes.Contains(frag, []byte("moof")) || !bytes.Contains(frag, []byte("mdat")) {
		t.Fatalf("invalid audio fragment")
	}
}

func TestSplitAnnexB(t *testing.T) {
	stream := []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1e, 0, 0, 1, 0x68, 0xce, 0, 0, 0, 1, 0x65, 0xaa}
	units, err := splitAnnexB(stream)
	if err != nil {
		t.Fatalf("splitAnnexB error: %v", err)
	}
	if len(units) != 3 {
		t.Fatalf("expected 3 NALUs, got %d", len(units))
	}
	if units[0][0] != 0x67 || units[1][0] != 0x68 || units[2][0] != 0x65 {
		t.Fatalf("unexpected NALU headers: %x %x %x", units[0][0], units[1][0], units[2][0])
	}
}
