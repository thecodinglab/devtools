; The highlight query of bash for devtools (internal/syntax), copied from
; upstream because go:embed cannot reach a file of another module. The
; query is unchanged.
; Licences: the LICENSE-* files beside this one. Versions: ../VERSIONS.
; A change made here is marked with a comment starting "devtools:".

; ---- github.com/tree-sitter/tree-sitter-bash v0.25.1, queries/highlights.scm

[
  (string)
  (raw_string)
  (heredoc_body)
  (heredoc_start)
] @string

(command_name) @function

(variable_name) @property

[
  "case"
  "do"
  "done"
  "elif"
  "else"
  "esac"
  "export"
  "fi"
  "for"
  "function"
  "if"
  "in"
  "select"
  "then"
  "unset"
  "until"
  "while"
] @keyword

(comment) @comment

(function_definition name: (word) @function)

(file_descriptor) @number

[
  (command_substitution)
  (process_substitution)
  (expansion)
]@embedded

[
  "$"
  "&&"
  ">"
  ">>"
  "<"
  "|"
] @operator

(
  (command (_) @constant)
  (#match? @constant "^-")
)
