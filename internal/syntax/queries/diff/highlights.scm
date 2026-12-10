; The highlight query of diff for devtools (internal/syntax), copied from
; upstream because go:embed cannot reach a file of another module. The
; query is unchanged.
; Licences: the LICENSE-* files beside this one. Versions: ../VERSIONS.
; A change made here is marked with a comment starting "devtools:".

; ---- github.com/tree-sitter-grammars/tree-sitter-diff v0.2.0, queries/highlights.scm

(comment) @comment @spell

[
  (addition)
  (new_file)
] @diff.plus

[
  (deletion)
  (old_file)
] @diff.minus

(change) @diff.delta

(commit) @constant

(location) @attribute

(command
  "diff" @function
  (argument) @variable.parameter)

(filename) @string.special.path

(special) @string.special

"\\" @punctuation.special

(mode) @number

; devtools: this pattern is left out. Its priority of 95 puts the
; markers below the colour of their line in editors that have
; priorities; devtools has none, and the innermost capture would win, so
; without the pattern a + or - marker takes the colour of its line.
; ([
;   ".."
;   "+"
;   "++"
;   "+++"
;   "++++"
;   ">"
;   "-"
;   "--"
;   "---"
;   "----"
;   "<"
;   "!"
; ] @punctuation.special
;   (#set! priority 95))

[
  (binary_change)
  (similarity)
  (dissimilarity)
  (file_change)
] @label

(index
  "index" @keyword)

(similarity
  (score) @number
  "%" @number)

(dissimilarity
  (score) @number
  "%" @number)

(binary_patch
  [
    "GIT"
    "binary"
    "patch"
  ] @label)

(binary_hunk
  [
    "literal"
    "delta"
  ] @keyword
  (size) @number)

forward: (binary_hunk
  (payload) @diff.plus)

reverse: (binary_hunk
  (payload) @diff.minus)
