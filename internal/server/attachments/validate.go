package attachments

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "golang.org/x/image/webp"
)

const (
	// DefaultMaxBytes is the default per-image hard upload limit (5 MiB).
	DefaultMaxBytes int64 = 5 * 1024 * 1024
	// DefaultMaxPerMessage is the default maximum images bound to a single user message.
	DefaultMaxPerMessage = 4
	// DefaultMaxPerSession is the default maximum images allowed per session.
	DefaultMaxPerSession = 50
	// DefaultMaxTotalBytes is the default global attachment disk quota (1 GiB).
	DefaultMaxTotalBytes int64 = 1 * 1024 * 1024 * 1024
	// DefaultDraftTTL is the default lifetime for unbound draft attachments.
	DefaultDraftTTL = 24 * time.Hour
	// DefaultGCInterval is the default background garbage collection interval.
	DefaultGCInterval = 1 * time.Hour
	// DefaultMaxUploadConcurrency bounds simultaneous in-flight upload reads/validations.
	DefaultMaxUploadConcurrency = 8

	// MaxImageEdge is the maximum allowed pixel width or height on any edge.
	MaxImageEdge = 8192
	// MaxImagePixels is the maximum allowed total pixel count (33MP) to block decompression bombs.
	MaxImagePixels int64 = 33554432
	// MaxFilenameRunes is the maximum sanitized display filename length.
	MaxFilenameRunes = 255
)

var (
	// ErrTooLarge indicates the uploaded payload exceeded the configured byte limit.
	ErrTooLarge = errors.New("attachments: file exceeds maximum allowed size")
	// ErrUnsupportedMediaType indicates the file is not a valid static PNG/JPEG/WebP image.
	ErrUnsupportedMediaType = errors.New("attachments: unsupported or invalid image media type")
	// ErrDimensionsExceeded indicates image width, height, or total pixel count is invalid or too large.
	ErrDimensionsExceeded = errors.New("attachments: image dimensions exceed allowed bounds")
	// ErrInvalidPath indicates a malformed session ID, attachment ID, extension, or storage key.
	ErrInvalidPath = errors.New("attachments: invalid session or storage path")
	// ErrNotFound indicates the attachment blob does not exist on storage.
	ErrNotFound = errors.New("attachments: file not found")
)

// ValidatedImage contains the verified image bytes and canonical metadata extracted
// by zero-trust header sniffing and image.DecodeConfig.
type ValidatedImage struct {
	Data      []byte
	MIMEType  string
	Extension string
	Width     int
	Height    int
	SizeBytes int64
	SHA256    string
}

// ValidateImageReader enforces the three-step zero-trust validation pipeline:
//  1. Hard byte cap via LimitReader (blocks unbounded uploads).
//  2. Magic-byte sniffing via http.DetectContentType (strictly PNG/JPEG/WebP).
//  3. Real image header decoding via image.DecodeConfig + animated WebP (VP8X/ANIM/ANMF)
//     rejection + edge & total pixel decompression-bomb bounds.
func ValidateImageReader(r io.Reader, maxBytes int64) (*ValidatedImage, error) {
	if r == nil {
		return nil, fmt.Errorf("nil reader: %w", ErrUnsupportedMediaType)
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}

	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, fmt.Errorf("request body limit exceeded: %w", ErrTooLarge)
		}
		return nil, fmt.Errorf("read attachment payload: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty image payload: %w", ErrUnsupportedMediaType)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("payload size exceeds %d bytes: %w", maxBytes, ErrTooLarge)
	}

	return ValidateImageBytes(data, maxBytes)
}

// ValidateImageBytes validates an in-memory image payload against the zero-trust rules.
func ValidateImageBytes(data []byte, maxBytes int64) (*ValidatedImage, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty image payload: %w", ErrUnsupportedMediaType)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("payload size exceeds %d bytes: %w", maxBytes, ErrTooLarge)
	}

	head := data
	if len(head) > 512 {
		head = data[:512]
	}
	sniffedMIME := http.DetectContentType(head)

	var expectedFormat, ext string
	switch sniffedMIME {
	case "image/png":
		expectedFormat = "png"
		ext = ".png"
	case "image/jpeg":
		expectedFormat = "jpeg"
		ext = ".jpg"
	case "image/webp":
		expectedFormat = "webp"
		ext = ".webp"
	default:
		return nil, fmt.Errorf("detected mime %q is not allowed: %w", sniffedMIME, ErrUnsupportedMediaType)
	}

	if sniffedMIME == "image/png" {
		animated, pngErr := checkPNGAnimated(data)
		if pngErr != nil {
			return nil, fmt.Errorf("invalid png container: %w", ErrUnsupportedMediaType)
		}
		if animated {
			return nil, fmt.Errorf("animated png (apng) is not allowed: %w", ErrUnsupportedMediaType)
		}
	}

	if sniffedMIME == "image/webp" {
		animated, webpErr := checkWebPAnimated(data)
		if webpErr != nil {
			return nil, fmt.Errorf("invalid webp container: %w", ErrUnsupportedMediaType)
		}
		if animated {
			return nil, fmt.Errorf("animated webp is not allowed: %w", ErrUnsupportedMediaType)
		}
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode image header (%s): %v: %w", sniffedMIME, err, ErrUnsupportedMediaType)
	}
	if format != expectedFormat {
		return nil, fmt.Errorf("header format %q does not match sniffed %q: %w", format, expectedFormat, ErrUnsupportedMediaType)
	}

	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("non-positive image dimensions %dx%d: %w", cfg.Width, cfg.Height, ErrDimensionsExceeded)
	}
	if cfg.Width > MaxImageEdge || cfg.Height > MaxImageEdge {
		return nil, fmt.Errorf("image dimensions %dx%d exceed max edge %d: %w", cfg.Width, cfg.Height, MaxImageEdge, ErrDimensionsExceeded)
	}
	totalPixels := int64(cfg.Width) * int64(cfg.Height)
	if totalPixels > MaxImagePixels {
		return nil, fmt.Errorf("image total pixels %d exceed max %d: %w", totalPixels, MaxImagePixels, ErrDimensionsExceeded)
	}

	sum := sha256.Sum256(data)
	return &ValidatedImage{
		Data:      data,
		MIMEType:  sniffedMIME,
		Extension: ext,
		Width:     cfg.Width,
		Height:    cfg.Height,
		SizeBytes: int64(len(data)),
		SHA256:    hex.EncodeToString(sum[:]),
	}, nil
}

// checkPNGAnimated inspects PNG chunks (RFC 2083 + APNG spec) to reject
// animated PNG files carrying an acTL (Animation Control), fcTL, or fdAT chunk.
func checkPNGAnimated(data []byte) (bool, error) {
	pngSig := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if len(data) < len(pngSig)+12 || !bytes.Equal(data[:8], pngSig) {
		return false, errors.New("missing PNG signature")
	}

	offset := 8
	for offset+12 <= len(data) {
		chunkLen := binary.BigEndian.Uint32(data[offset : offset+4])
		chunkType := string(data[offset+4 : offset+8])
		switch chunkType {
		case "acTL", "fcTL", "fdAT":
			return true, nil
		case "IEND":
			if chunkLen != 0 {
				return false, errors.New("invalid non-empty PNG IEND chunk")
			}
			end := uint64(offset) + 12 + uint64(chunkLen)
			if end > uint64(len(data)) {
				return false, errors.New("truncated PNG IEND chunk")
			}
			// R-18: Reject any trailing bytes after IEND (prevents validStaticPNG || APNG smuggling).
			if end != uint64(len(data)) {
				return false, errors.New("trailing data after PNG IEND chunk")
			}
			return false, nil
		}
		// Each chunk is 4(len) + 4(type) + chunkLen + 4(crc).
		next := uint64(offset) + 12 + uint64(chunkLen)
		if next > uint64(len(data)) {
			return false, errors.New("truncated PNG chunk")
		}
		offset = int(next)
	}
	return false, errors.New("missing PNG IEND chunk")
}

// checkWebPAnimated inspects a RIFF/WEBP container to reject animated multi-frame WebP files.
// Per RFC 9649, animated WebP carries a VP8X chunk with bit 1 (0x02, Animation flag) set
// and/or ANIM / ANMF chunks.
func checkWebPAnimated(data []byte) (bool, error) {
	if len(data) < 20 {
		return false, errors.New("webp payload too short")
	}
	if string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return false, errors.New("missing RIFF/WEBP signature")
	}

	offset := 12
	for offset+8 <= len(data) {
		fourCC := string(data[offset : offset+4])
		chunkSize := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
		payloadStart := offset + 8

		switch fourCC {
		case "VP8X":
			if chunkSize < 10 || payloadStart+10 > len(data) {
				return false, errors.New("truncated VP8X chunk")
			}
			// Byte 0 of VP8X payload is the flags field; bit 1 (0x02) is Animation.
			flags := data[payloadStart]
			if flags&0x02 != 0 {
				return true, nil
			}
		case "ANIM", "ANMF":
			return true, nil
		}

		// Advance to next chunk; RIFF pads odd-sized chunks with a single zero byte.
		paddedSize := uint64(chunkSize)
		if paddedSize%2 == 1 {
			paddedSize++
		}
		next := uint64(payloadStart) + paddedSize
		if next > uint64(len(data)) {
			break
		}
		offset = int(next)
	}

	return false, nil
}

// SanitizeFilename strips directory components, control characters, and null bytes,
// returning a safe display-only filename truncated to MaxFilenameRunes.
// The returned string must NEVER be used to construct filesystem paths.
func SanitizeFilename(raw string) string {
	cleaned := strings.ReplaceAll(raw, "\x00", "")
	cleaned = strings.ReplaceAll(cleaned, "\\", "/")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}

	base := path.Base(cleaned)
	if base == "." || base == ".." || base == "/" {
		return ""
	}

	var b strings.Builder
	b.Grow(len(base))
	for _, r := range base {
		if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
			continue
		}
		if r == '/' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}

	result := strings.TrimSpace(b.String())
	if result == "." || result == ".." {
		return ""
	}
	if utf8.RuneCountInString(result) > MaxFilenameRunes {
		runes := []rune(result)
		result = string(runes[:MaxFilenameRunes])
	}
	return result
}
