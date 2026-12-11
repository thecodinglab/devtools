package tui

import (
	"encoding/binary"
	"image"
	"image/color"
)

// What decoding an image costs in memory (image.go, decodeImage). The
// header of a foreign file is read before the file is decoded, and the
// decode is refused when it would allocate more than maxDecodeBytes. The
// count of pixels alone does not bound that: Go's PNG decoder takes eight
// bytes a pixel for an image of 16 bits a channel and two buffers of a
// whole row, so a canvas of 16 Mi pixels one row tall costs 384 MiB, and a
// progressive JPEG keeps four bytes of coefficients per pixel of each
// component. Each estimate follows what the standard library (Go 1.26)
// allocates for its format and errs on the large side; it counts the
// decoded image, the buffers kept while decoding, a conversion of the
// whole image where the decoder makes one, the state of a decoder
// whatever the size (decodeSlack) and the preview shrink makes. It leaves
// out the tables flate allocates afresh for each compressed block of a
// PNG: garbage in proportion to the file, not to the image, which the
// next collection takes.

// maxDecodeBytes bounds what one decode allocates, by decodeCost: with
// imageLoads decodes at once at most 256 MiB, besides the files read
// (harness.MaxImageBytes each). An image of 8 bits a channel at
// maxImagePixels costs about 100 MiB.
const maxDecodeBytes = 128 << 20

// decodeSlack is what a decoder takes whatever the size of the image: the
// window and tables of flate, the Huffman tables of a JPEG, its readers.
// About 75 KB for a PNG and 20 KB for a JPEG were measured; a MiB covers
// both with room.
const decodeSlack = 1 << 20

// previewBytes is the most a preview takes (shrink): previewMax square in
// NRGBA.
const previewBytes = 4 * previewMax * previewMax

// decodeFormat is the format of an image, by its magic bytes.
type decodeFormat uint8

const (
	formatPNG decodeFormat = iota
	formatJPEG
	formatGIF
)

// decodeCost is the estimate, in bytes, of what decoding data, an image of
// format whose header gave cfg, allocates.
func decodeCost(format decodeFormat, data []byte, cfg image.Config) int64 {
	switch format {
	case formatPNG:
		return pngCost(data, cfg) + decodeSlack + previewBytes
	case formatJPEG:
		return jpegCost(data, cfg) + decodeSlack + previewBytes
	}
	// GIF: the first frame, which lies within the logical screen of cfg,
	// is one byte a pixel, and an interlaced frame is copied once more.
	return 2*int64(cfg.Width)*int64(cfg.Height) + decodeSlack + previewBytes
}

// pngCost is what Go's PNG decoder allocates for data: the image, at one
// byte a pixel when paletted and else four (eight at 16 bits a channel),
// since a gray image with a transparent colour is decoded to NRGBA; two
// rows of the raw data; and for an interlaced image the largest pass
// besides the image, counted as a second image. A header the decoder
// would take but this does not read is counted as the worst: eight bytes
// a pixel, interlaced.
func pngCost(data []byte, cfg image.Config) int64 {
	w, h := int64(cfg.Width), int64(cfg.Height)
	// The IHDR chunk follows the 8 bytes of the signature: its length and
	// type, then width, height, bit depth, colour type, compression,
	// filter and interlace.
	if len(data) < 29 || string(data[12:16]) != imageMagic.ihdr {
		return 2*8*w*h + 2*(1+8*w)
	}
	depth, kind, interlaced := int64(data[24]), data[25], data[28] != 0
	if iw, ih := binary.BigEndian.Uint32(data[16:20]), binary.BigEndian.Uint32(data[20:24]); int64(iw) != w || int64(ih) != h {
		return 2*8*w*h + 2*(1+8*w)
	}
	channels := map[byte]int64{0: 1, 2: 3, 3: 1, 4: 2, 6: 4}[kind]
	pixel := int64(4)
	switch {
	case kind == 3:
		pixel = 1
	case depth == 16:
		pixel = 8
	}
	img := pixel * w * h
	rows := 2 * (1 + (max(channels, 1)*depth*w+7)/8)
	if interlaced {
		img *= 2
	}
	return img + rows
}

// jpegCost is what Go's JPEG decoder allocates for data: the planes of
// its components in whole blocks of 8 by 8 (padded to whole MCUs), a
// conversion of the whole image to RGBA or CMYK where the colour model is
// RGB or CMYK, and for a progressive JPEG the coefficients of every
// block, 256 bytes each. Without a frame header this reads, it is counted
// as the worst Go decodes: four components unsubsampled, converted, and
// progressive.
func jpegCost(data []byte, cfg image.Config) int64 {
	progressive, comps, ok := jpegFrame(data)
	if !ok || len(comps) == 0 {
		w, h := int64(cfg.Width+31), int64(cfg.Height+31)
		return (4 + 4 + 4*4) * w * h
	}
	// The MCUs across and down, by the first component's sampling, as
	// the decoder counts them; a single component is sampled 1 by 1.
	if len(comps) == 1 {
		comps[0] = [2]int{1, 1}
	}
	h0, v0 := int64(comps[0][0]), int64(comps[0][1])
	mxx := (int64(cfg.Width) + 8*h0 - 1) / (8 * h0)
	myy := (int64(cfg.Height) + 8*v0 - 1) / (8 * v0)
	var blocks int64
	for _, c := range comps {
		blocks += mxx * myy * int64(c[0]) * int64(c[1])
	}
	cost := 64 * blocks
	if cfg.ColorModel == color.RGBAModel || cfg.ColorModel == color.CMYKModel {
		cost += 4 * (8 * h0 * mxx) * (8 * v0 * myy)
	}
	if progressive {
		cost += 256 * blocks
	}
	return cost
}

// jpegFrame finds the frame header of a JPEG the standard library decodes
// (SOF0, SOF1 or SOF2) among the segments before its first scan, as the
// decoder walks them: fill bytes and bytes that are no marker skipped,
// markers without a length stepped over. It reports whether the frame is
// progressive and the sampling factors (across, down) of each component.
// The walk reads data only, which is at most harness.MaxImageBytes, and
// every step moves forward.
func jpegFrame(data []byte) (progressive bool, comps [][2]int, ok bool) {
	i := 2
	for i+1 < len(data) {
		if data[i] != 0xff {
			i++
			continue
		}
		j := i + 1
		for j < len(data) && data[j] == 0xff {
			j++
		}
		if j >= len(data) {
			return false, nil, false
		}
		marker := data[j]
		i = j + 1
		switch {
		case marker == 0x00, marker == 0x01, marker >= 0xd0 && marker <= 0xd8:
			continue
		case marker == 0xd9, marker == 0xda:
			return false, nil, false
		}
		if i+2 > len(data) {
			return false, nil, false
		}
		n := int(binary.BigEndian.Uint16(data[i:]))
		if n < 2 || i+n > len(data) {
			return false, nil, false
		}
		seg := data[i+2 : i+n]
		i += n
		if marker != 0xc0 && marker != 0xc1 && marker != 0xc2 {
			continue
		}
		// Precision, height, width, the count of components, then three
		// bytes for each: its id, its sampling (across in the high
		// nibble) and its quantization table.
		if len(seg) < 6 || len(seg) < 6+3*int(seg[5]) || seg[5] == 0 || seg[5] > 4 {
			return false, nil, false
		}
		for c := range int(seg[5]) {
			hv := seg[6+3*c+1]
			h, v := int(hv>>4), int(hv&0x0f)
			if h < 1 || h > 4 || v < 1 || v > 4 {
				return false, nil, false
			}
			comps = append(comps, [2]int{h, v})
		}
		return marker == 0xc2, comps, true
	}
	return false, nil, false
}
