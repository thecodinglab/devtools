package platform

import (
	"context"
	"errors"
	"os"
	"strings"
)

// The clipboard of macOS: the general pasteboard, read by osascript with a
// script of JavaScript for Automation (pasteboardScript). The pasteboard
// names its types with UTIs; they are given and taken here as the MIME
// types of the other systems. Every image the pasteboard can show (TIFF,
// HEIC, a PDF page) is offered as image/png, converted when the
// pasteboard holds no PNG of its own; copied files are text/uri-list.
func systemClipboard(env []string) (Clipboard, error) {
	if _, err := os.Stat(osascript); err != nil {
		return nil, ErrNoClipboard
	}
	return macClipboard{env: env}, nil
}

const osascript = "/usr/bin/osascript"

// pasteboardScript is run as `osascript -l JavaScript -e <script> <mode>
// [args]`. Modes: types prints the pasteboard's types, one per line; files
// prints the file URLs of copied files, one per line; png <path> writes the
// image as PNG to path; data <type> <path> writes the data of a type to
// path. png and data print "none" when the pasteboard holds no such thing.
const pasteboardScript = `ObjC.import('AppKit');
function run(argv) {
  var pb = $.NSPasteboard.generalPasteboard;
  var mode = argv[0];
  if (mode === 'types') {
    var ts = ObjC.deepUnwrap(pb.types);
    return ts ? ts.join('\n') : '';
  }
  if (mode === 'files') {
    var opts = $.NSDictionary.dictionaryWithObjectForKey($.NSNumber.numberWithBool(true), $.NSPasteboardURLReadingFileURLsOnlyKey);
    var urls = pb.readObjectsForClassesOptions($.NSArray.arrayWithObject($.NSURL), opts);
    var out = [];
    if (!urls.isNil()) {
      for (var i = 0; i < urls.count; i++) {
        var u = urls.objectAtIndex(i).filePathURL;
        if (!u.isNil()) out.push(ObjC.unwrap(u.absoluteString));
      }
    }
    return out.join('\n');
  }
  var data;
  if (mode === 'png') {
    data = pb.dataForType('public.png');
    if (data.isNil()) {
      var img = $.NSImage.alloc.initWithPasteboard(pb);
      if (img.isNil()) return 'none';
      var rep = $.NSBitmapImageRep.imageRepWithData(img.TIFFRepresentation);
      if (rep.isNil()) return 'none';
      data = rep.representationUsingTypeProperties(4, $.NSDictionary.dictionary); // NSBitmapImageFileTypePNG
    }
  } else if (mode === 'data') {
    data = pb.dataForType(argv[1]);
  } else {
    throw new Error('unknown mode ' + mode);
  }
  if (data.isNil()) return 'none';
  if (!data.writeToFileAtomically(argv[argv.length - 1], true)) throw new Error('cannot write the data');
  return 'ok';
}`

// utiTypes are the UTIs of the pasteboard that are offered, with their
// MIME types. "image" stands for every image the pasteboard can convert.
var utiTypes = map[string]string{
	"public.file-url":        "text/uri-list",
	"public.png":             "image/png",
	"public.jpeg":            "image/jpeg",
	"com.compuserve.gif":     "image/gif",
	"org.webmproject.webp":   "image/webp",
	"public.tiff":            "image",
	"public.heic":            "image",
	"public.heif":            "image",
	"com.microsoft.bmp":      "image",
	"com.adobe.pdf":          "application/pdf",
	"public.html":            "text/html",
	"public.rtf":             "text/rtf",
	"public.utf8-plain-text": "text/plain;charset=utf-8",
}

type macClipboard struct{ env []string }

func (c macClipboard) script(ctx context.Context, max int64, args ...string) ([]byte, error) {
	return runLimited(ctx, c.env, max, osascript, append([]string{"-l", "JavaScript", "-e", pasteboardScript}, args...)...)
}

func (c macClipboard) Types(ctx context.Context) ([]string, error) {
	out, err := c.script(ctx, 64<<10, "types")
	if err != nil {
		return nil, err
	}
	var types []string
	seen := map[string]bool{}
	add := func(t string) {
		if !seen[t] {
			seen[t] = true
			types = append(types, t)
		}
	}
	for _, uti := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		switch t := utiTypes[strings.TrimSpace(uti)]; t {
		case "":
		case "image":
			add("image/png") // converted
		default:
			add(t)
		}
	}
	return types, nil
}

func (c macClipboard) Read(ctx context.Context, typ string, max int64) ([]byte, error) {
	if typ == "text/uri-list" {
		return c.script(ctx, max, "files")
	}
	args := []string{"png"}
	if typ != "image/png" {
		uti := ""
		for u, t := range utiTypes {
			if t == typ {
				uti = u
			}
		}
		if uti == "" {
			return nil, errors.New("the clipboard has no " + typ)
		}
		args = []string{"data", uti}
	}
	f, err := os.CreateTemp("", "devtools-clipboard-*")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	f.Close()
	defer os.Remove(path)
	out, err := c.script(ctx, 1024, append(args, path)...)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(out)) != "ok" {
		return nil, errors.New("the clipboard has no " + typ)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Size() > max {
		return nil, ErrClipboardTooLarge
	}
	return os.ReadFile(path)
}
