// Frame-similarity helpers used by the key-sequence "repeat until" logic.
// We compare snapshot JPEGs from the HDMI capture pipeline against a
// reference frame to detect "screen changed" (e.g. BBS menu appeared) or
// "screen stable" (e.g. POST finished and we're sitting at a prompt).
//
// Implementation: average-hash (aHash). Decode the JPEG, sample a fixed
// 8x8 grid of luminance values, then bit-flag each cell against the
// 8x8 mean. The Hamming distance between two hashes is in [0,64] —
// JPEG-encoder noise on a static frame stays under ~5, while a real
// screen content swap is usually >20.

package api

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"math/bits"
	"time"
)

// imageHash returns the 64-bit average-hash of the JPEG bytes.
func imageHash(jpegBytes []byte) (uint64, error) {
	img, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		return 0, fmt.Errorf("decode jpeg: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return 0, fmt.Errorf("empty image")
	}

	var samples [64]uint16 // 8-bit luminance, room to sum
	var sum uint32
	for gy := 0; gy < 8; gy++ {
		for gx := 0; gx < 8; gx++ {
			// Sample at the cell center to avoid grid-edge aliasing.
			sx := b.Min.X + gx*w/8 + w/16
			sy := b.Min.Y + gy*h/8 + h/16
			r, g, bl, _ := img.At(sx, sy).RGBA()
			// Rec. 601 luma, all 16-bit values from RGBA() shifted to 8-bit.
			lum := (299*r + 587*g + 114*bl) / 1000
			samples[gy*8+gx] = uint16(lum >> 8)
			sum += uint32(lum >> 8)
		}
	}
	mean := uint16(sum / 64)
	var hash uint64
	for i, s := range samples {
		if s >= mean {
			hash |= uint64(1) << uint(i)
		}
	}
	return hash, nil
}

// imageDistance returns the Hamming distance between two aHash values.
// Range [0,64]. ~0-5 = nearly identical; >15 = clearly different.
func imageDistance(a, b uint64) int {
	return bits.OnesCount64(a ^ b)
}

// frameRefresh captures a fresh snapshot and returns its aHash. The
// timeout is what we'll wait for the native subprocess to write the
// JPEG file (typically tens of ms when streaming is active, or up to
// ~2s on a cold V4L2 kick — see internal/native/server.go).
func frameRefresh(timeout time.Duration) (uint64, error) {
	data, _, err := triggerSnapshot(timeout)
	if err != nil {
		return 0, err
	}
	return imageHash(data)
}
