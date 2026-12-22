package proto

import "errors"

// Pane images (capability graphics). A program in a pane may send kitty
// graphics with Unicode placeholders: the pane keeps the images it
// transmitted and their virtual placements, and its rows carry the
// placeholder cells like any other text (internal/graphics). A window that
// draws images gets them on its connection, beside the frames: image.put
// carries an image's data in chunks, image.place its placements, image.del
// takes it away. The server sends them only for the panes the connection
// displays, and only on a connection whose hello claims the capability;
// what a window was sent for a pane stays valid while the pane stays in
// its displayed set.
//
// The rules a window keeps:
//
//   - It keeps the images of a displayed pane only. Once a pane leaves the
//     displayed set (view.ok of another view, view.ended, view.clear, or a
//     delta that changes the tab), its images and a transfer of them still
//     in chunks are dropped; when the pane is shown again the server sends
//     every image of it again. An image message for a pane the window does
//     not display is ignored.
//   - image.put with off 0 starts the image id of the pane; the chunks that
//     follow carry the next bytes in order, every one but the last with
//     more, and the last ends at size. The image under the id, when there
//     is one, is replaced once the last chunk came, and has no placement
//     until the image.place that follows. No other image.put of the
//     connection comes between the first chunk of an image and its last.
//   - image.del removes the image id of the pane and its placements, and
//     aborts a transfer of it still in chunks: the server sends it for an
//     image the program deleted, replaced or lost to the bounds of the
//     store while its chunks went out.
//   - image.resend asks the server to send every image of the displayed
//     panes again, as to a new connection: the window keeps none of them
//     any more (it lost its terminal's images, say).
//
// Image messages never wait behind a frame: the server sends the frames
// that are due first and an image message only when none is, at most
// MaxImageChunk of data at a time, so a typed key's frame is late by one
// chunk at most.

// CapGraphics: image.put, image.place, image.del and image.resend. Every
// server that knows them lists it; a window that draws images claims it
// in its hello. A server never sends images to a connection that did not
// claim it, and a window never asks a server without it, so either peer
// without the capability behaves as before.
const CapGraphics = "graphics"

// CapGraphicsReport: a pane sends a program that enabled DEC private mode 2031
// (colour scheme reports) the report again when the answer to the kitty
// graphics query changes, as windows that draw images come and go. A program
// in a pane of a server without it has to ask from time to time.
const CapGraphicsReport = "graphics-report"

// Message types of the pane images.
const (
	TypeImagePut    = "image.put"
	TypeImagePlace  = "image.place"
	TypeImageDel    = "image.del"
	TypeImageResend = "image.resend"
)

// Limits of the pane images. MaxImage and MaxImagePlacements are the
// bounds of a pane's image store (internal/graphics), MaxImageSide the
// width and height in pixels it takes, MaxImagePane bounds a pane id.
const (
	MaxImageChunk      = 1 << 20  // image.put.data per message, decoded; under MaxMessage once in base64
	MaxImage           = 32 << 20 // image.put.size: the bytes of one image's data
	MaxImagePlacements = 64       // image.place.placements
	MaxImageSide       = 10000    // image.put.width and height, in pixels
	MaxImagePane       = 64       // bytes of the pane id of an image message
)

// Formats of image.put, kitty's numbers: pixels of three or four bytes,
// or a PNG file.
const (
	ImageRGB  = 24
	ImageRGBA = 32
	ImagePNG  = 100
)

func init() {
	register(func() Typed { return &ImagePut{} })
	register(func() Typed { return &ImagePlace{} })
	register(func() Typed { return &ImageDel{} })
	register(func() Typed { return &ImageResend{} })
}

// ImagePut is image.put, from the server: one chunk of the data of the
// image ID of Pane. Gen names the data: it changes whenever the program
// transmits other data under the id and is the same in every chunk of one
// image. Format, Width, Height, Compressed, PNGSize and Size describe the
// whole image and are the same in every chunk; Width and Height are 0
// when the program did not state them (a PNG states its own). The data is
// as the program sent it: a PNG file, or pixels row by row,
// zlib-compressed when Compressed, Size bytes in all. PNGSize is the
// bytes of a compressed PNG once inflated, as the program stated them
// (kitty's S, which a terminal needs to inflate it); 0 when not stated,
// and always for any other image. Data are the bytes from Off on; More is
// set on every chunk but the last.
//
// The image id travels as "image": "id" is the envelope's request id
// (4.1), which a notification leaves out.
type ImagePut struct {
	Pane       string `json:"pane"`
	ID         uint32 `json:"image"`
	Gen        uint64 `json:"gen"`
	Format     int    `json:"format"`
	Width      uint32 `json:"width,omitempty"`
	Height     uint32 `json:"height,omitempty"`
	Compressed bool   `json:"compressed,omitempty"`
	PNGSize    uint32 `json:"pngSize,omitempty"`
	Size       int    `json:"size"`
	Off        int    `json:"off"`
	Data       []byte `json:"data"`
	More       bool   `json:"more,omitempty"`
}

// ImagePlace is image.place, from the server: the virtual placements of
// the image ID of Pane, all of them, replacing the ones before. An empty
// list leaves the image without a placement.
type ImagePlace struct {
	Pane       string           `json:"pane"`
	ID         uint32           `json:"image"`
	Placements []ImagePlacement `json:"placements"`
}

// ImagePlacement is one virtual placement: an area of Cols by Rows cells
// shown wherever the program writes the placeholder cells of the image
// (and of the placement ID, 0 when it gave none). A side of 0 is worked
// out from the image's pixels and the size of a cell, as kitty does.
type ImagePlacement struct {
	ID   uint32 `json:"id"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// ImageDel is image.del, from the server: the image ID of Pane is gone,
// and a transfer of it still in chunks is aborted.
type ImageDel struct {
	Pane string `json:"pane"`
	ID   uint32 `json:"image"`
}

// ImageResend is image.resend, a notification from a window: send every
// image of the displayed panes again.
type ImageResend struct{}

func (ImagePut) Type() string    { return TypeImagePut }
func (ImagePlace) Type() string  { return TypeImagePlace }
func (ImageDel) Type() string    { return TypeImageDel }
func (ImageResend) Type() string { return TypeImageResend }

// checkImagePane checks the pane and the id every image message names.
func checkImagePane(pane string, id uint32) error {
	switch {
	case pane == "":
		return errors.New("pane is missing")
	case len(pane) > MaxImagePane:
		return errors.New("pane is longer than 64 bytes")
	case id == 0:
		return errors.New("id is missing")
	}
	return nil
}

// Check reports what makes the chunk invalid: no pane or id, a gen of 0,
// a format other than 24, 32 or 100, a width or height above
// MaxImageSide, a PNG size above MaxImage or of an image that is not a
// compressed PNG, a size of 0 or above MaxImage, no data or more than
// MaxImageChunk of it, data that starts before 0 or ends past size, and
// More that does not say whether bytes are left.
func (q ImagePut) Check() error {
	if err := checkImagePane(q.Pane, q.ID); err != nil {
		return err
	}
	switch {
	case q.Gen == 0:
		return errors.New("gen is missing")
	case q.Format != ImageRGB && q.Format != ImageRGBA && q.Format != ImagePNG:
		return errors.New("format must be 24, 32 or 100")
	case q.Width > MaxImageSide || q.Height > MaxImageSide:
		return errors.New("width and height are at most 10000 pixels")
	case q.PNGSize > MaxImage:
		return errors.New("pngSize is above 32 MiB")
	case q.PNGSize != 0 && (q.Format != ImagePNG || !q.Compressed):
		return errors.New("pngSize is only of a compressed PNG")
	case q.Size <= 0:
		return errors.New("size must be positive")
	case q.Size > MaxImage:
		return errors.New("size is above 32 MiB")
	case len(q.Data) == 0:
		return errors.New("data is missing")
	case len(q.Data) > MaxImageChunk:
		return errors.New("data is above 1 MiB")
	case q.Off < 0 || q.Off > q.Size-len(q.Data):
		return errors.New("the data does not lie within size")
	case q.More != (q.Off+len(q.Data) < q.Size):
		return errors.New("more must be set exactly when bytes are left")
	}
	return nil
}

// Check reports what makes the placements invalid: no pane or id, more
// than MaxImagePlacements of them, or a side that is negative or larger
// than the largest pane area (MaxCols by MaxRows).
func (q ImagePlace) Check() error {
	if err := checkImagePane(q.Pane, q.ID); err != nil {
		return err
	}
	if len(q.Placements) > MaxImagePlacements {
		return errors.New("more than 64 placements")
	}
	for _, p := range q.Placements {
		if p.Cols < 0 || p.Cols > MaxCols || p.Rows < 0 || p.Rows > MaxRows {
			return errors.New("a placement is larger than 1000 by 500 cells")
		}
	}
	return nil
}

// Check reports a missing pane or id.
func (q ImageDel) Check() error { return checkImagePane(q.Pane, q.ID) }
