; The highlight query of html for devtools (internal/syntax), copied from
; upstream because go:embed cannot reach a file of another module. The
; query is unchanged.
; Licences: the LICENSE-* files beside this one. Versions: ../VERSIONS.
; A change made here is marked with a comment starting "devtools:".

; ---- github.com/tree-sitter/tree-sitter-html v0.23.2, queries/highlights.scm

(tag_name) @tag
(erroneous_end_tag_name) @tag.error
(doctype) @constant
(attribute_name) @attribute
(attribute_value) @string
(comment) @comment

[
  "<"
  ">"
  "</"
  "/>"
] @punctuation.bracket
