package cli

import (
	"context"
	"errors"
	"os"
	"testing"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/ai/store"
)

func TestThePickerPreviewsAndDeletesAConversationOfTheStore(t *testing.T) {
	d := store.At(t.TempDir())
	if err := os.MkdirAll(d.Conversations(), 0o700); err != nil {
		t.Fatal(err)
	}
	id := store.NewID()
	log, err := d.OpenItemLog(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []harness.Item{{ID: "u", Type: harness.ItemUser, Text: "hello"}, {ID: "a", Type: harness.ItemAgent, Text: "hi"}} {
		if err := log.Append(store.Entry{Item: it}); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	r := index.Result{Ref: index.Ref{Source: index.SourceDevtools, ID: id}}

	items, err := aiPreview(d)(context.Background(), r)
	if err != nil || len(items) != 2 || items[0].Text != "hello" || items[1].Text != "hi" {
		t.Fatalf("the preview = %+v, %v", items, err)
	}
	if items, err := aiPreview(d)(context.Background(), index.Result{Ref: index.Ref{Source: index.SourceClaude, ID: id}}); err != nil || items != nil {
		t.Fatalf("the preview of a conversation of Claude Code = %+v, %v", items, err)
	}

	remove := aiRemover(d)
	if err := remove(context.Background(), index.Result{Ref: index.Ref{Source: index.SourceCodex, ID: id}}); err == nil {
		t.Fatal("a conversation of Codex was deleted")
	}
	lock, err := d.Lock(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := remove(context.Background(), r); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("the delete of a running conversation = %v, want ErrBusy", err)
	}
	lock.Release()
	if err := remove(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.ItemsPath(id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the item log is left: %v", err)
	}
}
