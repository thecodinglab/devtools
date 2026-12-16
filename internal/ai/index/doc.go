// Package index finds the conversations of devtools ai on this machine
// (section 5 of docs/ai-plan.md, "The index" and "Search scopes"; section
// 7 for the shapes the tools return): their records with their item logs.
// The sessions Claude Code and Codex keep themselves are never listed nor
// read as conversations of their own; a text search also reads the Claude
// sessions under <home>/.claude/projects and the Codex threads, which come
// from Codex's app-server (harness/codex.OpenThreads), that a conversation
// ran, so that a conversation is found by what only its harness kept. The
// index never reads Codex's files. Index lists the conversations, filtered
// by one of four scopes (ResolveScope), searched by text and paged by an
// opaque cursor, and reads any one into turns of one shape. Working
// directories are compared by their canonical spelling, so that two
// spellings of one directory are one.
//
// Every read of a foreign file is bounded (section 9, "Bounded reads"):
//
//   - The light parse that lists Claude's sessions reads at most the first
//     and the last 64 KiB of each file, through a SectionReader, so a
//     listing costs at most 128 KiB per file whatever the file's size. Its
//     results are kept in memory by path, size and mtime, so a file that
//     has not changed is not read again.
//   - The full-text search reads at most 8 MiB of each file, 300 MB in all
//     and for 2 s, and reports when a bound cut it.
//   - Devtools's records are listed through store.Dir.Records, at most
//     store.MaxRecords of them; a text search reads at most the last 4 MiB
//     of each item log, 256 MiB in all and for 2 s.
//   - Codex is asked for at most 500 threads of a title listing, and at
//     most 2000 hits of a text search, within 20 s for the whole of a List.
//   - A Read returns at most 256 KiB of text. It reads an item log whole,
//     in bounded pieces and to the log's own bound (store.MaxItemLog), so
//     that every turn keeps its number, and keeps at most 64 MiB of the
//     turns it returns from; a later read goes on from the first it left
//     out.
//   - The .git of a directory of a workspace root is read through
//     discovery, at most 16 KiB of it, and only if it is a regular file.
//
// Only regular files are opened: a path is checked with Lstat first, a
// symlink is followed only to a regular file, and the file is opened
// non-blocking and checked again through its descriptor, so a fifo, a
// socket or a device named *.jsonl can neither block nor be read. A file
// that is corrupt, binary or unreadable is skipped and counted; it never
// fails a listing or a search.
//
// Transcript text is untrusted: what the index returns is data, to be
// fenced as untrusted wherever it is handed to a model (section 9).
package index
