package attachments

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func makeMinimalStaticPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode static png: %v", err)
	}
	return buf.Bytes()
}

func makePNGChunk(chunkType string, payload []byte) []byte {
	var buf bytes.Buffer
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	buf.Write(lenBuf[:])
	buf.WriteString(chunkType)
	buf.Write(payload)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(chunkType))
	_, _ = crc.Write(payload)
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc.Sum32())
	buf.Write(crcBuf[:])
	return buf.Bytes()
}

func TestBatch3_P2_ValidateImageRejectsAPNGAndAllowsStaticPNG(t *testing.T) {
	staticPNG := makeMinimalStaticPNG(t)

	// Static PNG must still be accepted.
	if _, err := ValidateImageBytes(staticPNG, DefaultMaxBytes); err != nil {
		t.Fatalf("static PNG rejected unexpectedly: %v", err)
	}

	// Inject a valid 8-byte acTL chunk immediately after IHDR (offset = 8 sig + 25 IHDR = 33).
	if len(staticPNG) < 33 || string(staticPNG[12:16]) != "IHDR" {
		t.Fatalf("unexpected static PNG layout")
	}
	var actlPayload [8]byte
	binary.BigEndian.PutUint32(actlPayload[0:4], 2) // num_frames = 2
	binary.BigEndian.PutUint32(actlPayload[4:8], 0) // num_plays = infinite
	actlChunk := makePNGChunk("acTL", actlPayload[:])

	apng := make([]byte, 0, len(staticPNG)+len(actlChunk))
	apng = append(apng, staticPNG[:33]...)
	apng = append(apng, actlChunk...)
	apng = append(apng, staticPNG[33:]...)

	if _, err := ValidateImageBytes(apng, DefaultMaxBytes); !errors.Is(err, ErrUnsupportedMediaType) {
		t.Fatalf("P2 FAILURE: APNG with acTL chunk should be rejected with ErrUnsupportedMediaType, got %v", err)
	}
}

func TestBatch4_R18_ValidateImageRejectsTrailingDataAfterPNGIEND(t *testing.T) {
	staticPNG := makeMinimalStaticPNG(t)

	// Concatenate a valid static PNG with an APNG / arbitrary trailing bytes after IEND.
	var actlPayload [8]byte
	binary.BigEndian.PutUint32(actlPayload[0:4], 2)
	actlChunk := makePNGChunk("acTL", actlPayload[:])

	concatenated := make([]byte, 0, len(staticPNG)+len(actlChunk))
	concatenated = append(concatenated, staticPNG...)
	concatenated = append(concatenated, actlChunk...)

	if _, err := ValidateImageBytes(concatenated, DefaultMaxBytes); !errors.Is(err, ErrUnsupportedMediaType) {
		t.Fatalf("R-18 FAILURE: PNG with trailing data after IEND should be rejected with ErrUnsupportedMediaType, got %v", err)
	}

	// Also reject arbitrary trailing garbage bytes after IEND.
	withGarbage := append(append([]byte(nil), staticPNG...), []byte("trailing-junk")...)
	if _, err := ValidateImageBytes(withGarbage, DefaultMaxBytes); !errors.Is(err, ErrUnsupportedMediaType) {
		t.Fatalf("R-18 FAILURE: PNG with trailing garbage after IEND should be rejected, got %v", err)
	}
}
