#!/bin/sh
# Writes the tables of the terminal's rows from the golden files of
# internal/client/rowfilter, which measures as the desktop does. Run it after
# those files were written anew.
set -eu
cd "$(dirname "$0")"
awk '
  BEGIN {
    print "// Written by ios/widths.sh from internal/client/rowfilter/testdata. The"
    print "// first and the last of each range of scalars, in order."
  }
  /^#/ { next }
  { list[$3] = list[$3] "    (0x" $1 ", 0x" $2 "),\n" }
  function table(name, what, says) {
    printf "\n/// %s\nlet %s: [(UInt32, UInt32)] = [\n%s]\n", says, name, list[what]
  }
  END {
    table("noCells", 0, "They take no cell on their own.")
    table("twoCells", 2, "They take two.")
    table("consonants", "consonant", "What a linker joins to the consonant before it.")
    table("linkers", "linker", "What joins two consonants.")
  }
' ../internal/client/rowfilter/testdata/widths.txt ../internal/client/rowfilter/testdata/conjuncts.txt > DevtoolsKit/Sources/Terminal/Widths.swift
