package proto

// Pasting the clipboard as files (capability drop). A window reads the
// clipboard of its own machine and hands it to the server of the shown pane
// as a drop: one or more files the server writes into a private directory
// of its machine. drop.put sends a file in chunks; drop.paste then pastes
// the shell-quoted paths of the drop's files into a pane as one bracketed
// paste, so that a program there (a coding agent, a shell) gets a path it
// can open on its own machine. Both are answered by the reader of the
// connection, in the order sent; a drop belongs to the connection that
// started it and is let go of when that connection ends.

// CapDrop: drop.put and drop.paste. A window asks a server without it for
// neither and says that pasting files needs a newer server.
const CapDrop = "drop"

// Message types of the drop.
const (
	TypeDropPut   = "drop.put"
	TypeDropPaste = "drop.paste"
)

// Limits of a drop.
const (
	MaxDropChunk = 1 << 20  // drop.put.data per message, decoded; under MaxMessage once in base64
	MaxDrop      = 32 << 20 // the bytes of one drop's files together
	MaxDropFiles = 32       // the files of one drop
	MaxDropName  = 255      // bytes of a file name
)

func init() {
	register(func() Typed { return &DropPut{} })
	register(func() Typed { return &DropPaste{} })
}

// DropPut adds data to a drop. Without Drop it starts a new one, whose name
// the ok carries; the connection's drop that was not pasted yet is let go
// of. Without Append the data is a new file of the drop called Name, a
// plain file name that is not yet in the drop; with Append it goes on the
// end of the drop's last file, which must be called Name.
type DropPut struct {
	Drop   string `json:"drop,omitempty"`
	Name   string `json:"name"`
	Append bool   `json:"append,omitempty"`
	Data   []byte `json:"data"`
}

// DropPutResult is the ok of drop.put: the drop the data went into.
type DropPutResult struct {
	Drop string `json:"drop"`
}

// DropPaste pastes the paths of the drop's files into the pane, which must
// be displayed on the connection, separated by spaces and each quoted for a
// shell where it needs it. The drop is complete then: it takes no more data.
type DropPaste struct {
	Drop string `json:"drop"`
	Pane string `json:"pane"`
}

// DropPasteResult is the ok of drop.paste: the paths pasted, in order.
type DropPasteResult struct {
	Paths []string `json:"paths"`
}

func (DropPut) Type() string   { return TypeDropPut }
func (DropPaste) Type() string { return TypeDropPaste }
