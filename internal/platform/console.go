package platform

import "os"

// ConsoleFont reports which code points the font of the Linux console on f
// can draw: the map from Unicode to the font's glyphs that the kernel keeps
// for the console (GIO_UNIMAP). It fails when f is no console of the Linux
// kernel, a pseudo-terminal among them, and on every other system; a code
// point outside the map is drawn by the kernel as a stand-in, a question
// mark with most fonts.
func ConsoleFont(f *os.File) (func(r rune) bool, error) { return consoleFont(f) }
