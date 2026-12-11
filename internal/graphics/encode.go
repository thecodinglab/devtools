package graphics

import (
	"encoding/base64"
	"strconv"
)

// ChunkMax is the most bytes of base64 one escape of a transmit carries,
// kitty's own limit for a chunk.
const ChunkMax = 4096

// The commands a client sends its own terminal to show the images of a
// pane: every one but the query is quiet (q=2), so the terminal answers
// none of them and no answer reaches the client's input. Kitty takes no
// other graphics command between the chunks of one transmit, so Transmit
// returns every chunk of one image as one piece, which the caller writes
// whole.

// Transmit is the transmit (a=t) of data as the image info.ID, in the
// format, size and compression info states, with the size of a compressed
// PNG once inflated (S) when info states it: one escape when its base64
// fits ChunkMax bytes, else chunks of ChunkMax bytes, the first with
// every key and m=1, the next ones with q=2 and m=1, and the last with
// q=2 and m=0.
func Transmit(info Info, data []byte) []byte {
	keys := []byte("a=t,f=")
	keys = strconv.AppendInt(keys, int64(info.Format), 10)
	if info.Width != 0 {
		keys = appendKey(keys, "s", info.Width)
	}
	if info.Height != 0 {
		keys = appendKey(keys, "v", info.Height)
	}
	if info.Compressed {
		keys = append(keys, ",o=z"...)
		if info.Format == FormatPNG && info.PNGSize != 0 {
			keys = appendKey(keys, "S", info.PNGSize)
		}
	}
	keys = appendKey(keys, "i", info.ID)
	keys = append(keys, ",q=2"...)
	payload := make([]byte, base64.StdEncoding.EncodedLen(len(data)))
	base64.StdEncoding.Encode(payload, data)
	if len(payload) <= ChunkMax {
		return escape(nil, keys, payload)
	}
	out := make([]byte, 0, len(payload)+(len(payload)/ChunkMax+1)*24+len(keys))
	for first := true; len(payload) > 0; first = false {
		n := min(len(payload), ChunkMax)
		chunk := payload[:n]
		payload = payload[n:]
		k := []byte("q=2")
		if first {
			k = keys
		}
		if len(payload) > 0 {
			k = append(k[:len(k):len(k)], ",m=1"...)
		} else {
			k = append(k[:len(k):len(k)], ",m=0"...)
		}
		out = escape(out, k, chunk)
	}
	return out
}

// Place is a virtual placement (a=p, U=1) of the image id over cols by
// rows cells, under the placement id placement when it is not 0.
func Place(id, placement uint32, cols, rows int) []byte {
	keys := appendKey([]byte("a=p,U=1"), "i", id)
	if placement != 0 {
		keys = appendKey(keys, "p", placement)
	}
	keys = appendKey(keys, "c", uint32(max(cols, 0)))
	keys = appendKey(keys, "r", uint32(max(rows, 0)))
	keys = append(keys, ",q=2"...)
	return escape(nil, keys, nil)
}

// Delete frees the image id with its placements and its data (a=d, d=I).
func Delete(id uint32) []byte {
	return escape(nil, append(appendKey([]byte("a=d,d=I"), "i", id), ",q=2"...), nil)
}

// Query is kitty's query (a=q) under the id id: an image of one black
// pixel in format 24, checked and not kept. It is not quiet: a terminal
// that knows the protocol answers it with i=id;OK.
func Query(id uint32) []byte {
	keys := appendKey([]byte("a=q,t=d,f=24,s=1,v=1"), "i", id)
	return escape(nil, keys, []byte(base64.StdEncoding.EncodeToString([]byte{0, 0, 0})))
}

// appendKey appends ",k=v" to keys.
func appendKey(keys []byte, k string, v uint32) []byte {
	keys = append(append(append(keys, ','), k...), '=')
	return strconv.AppendUint(keys, uint64(v), 10)
}

// escape appends the APC of one command to out: ESC _ G, the keys, the
// payload after ';' when there is one, and ST.
func escape(out, keys, payload []byte) []byte {
	out = append(append(out, "\x1b_G"...), keys...)
	if len(payload) > 0 {
		out = append(append(out, ';'), payload...)
	}
	return append(out, "\x1b\\"...)
}
