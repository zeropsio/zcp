#!/bin/sh
# Records the E1 merge-tree files: the page file on a base and two branches,
# and what git merge-tree (the merge HQ's box and zcp run) makes of them, with
# merge.conflictStyle=diff3 as zcp links merge asks for.
# Run from this directory: sh record.sh (needs git 2.38+).
set -eu
out=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
git init -q r && cd r
git config user.email t@example.test && git config user.name t
mkdir .zcp
cat > .zcp/links.jsonl <<'EOF'
{"service":"app","page":"api","label":"API","purpose":"api","path":"/api"}
{"service":"app","page":"guestbook","label":"Guestbook","purpose":"app","path":"/"}
{"service":"app","usual":"guestbook"}
EOF
git add -A && git commit -qm base && git branch base
record() { # case
  mkdir -p "$out/$1"
  git show base:.zcp/links.jsonl > "$out/$1/base.jsonl"
  git show a:.zcp/links.jsonl > "$out/$1/ours.jsonl"
  git show b:.zcp/links.jsonl > "$out/$1/theirs.jsonl"
  rm -f "$out/$1/merged.jsonl" "$out/$1/conflicted.jsonl"
  if tree=$(git -c merge.conflictStyle=diff3 merge-tree --write-tree --name-only a b); then
    git show "$tree:.zcp/links.jsonl" > "$out/$1/merged.jsonl"
  else
    git show "$(echo "$tree" | head -1):.zcp/links.jsonl" > "$out/$1/conflicted.jsonl"
  fi
  git checkout -q base && git branch -D a b -q
}
edit() { # branch sed-expression
  git checkout -q -b "$1" base
  sed "$2" .zcp/links.jsonl > x && mv x .zcp/links.jsonl
  git add -A && git commit -qm "$1"
}
# rival usual: a states Guestbook first; b adds Admin and states Admin first
edit a 's|{"service":"app","usual":"guestbook"}|{"service":"app","usual":"guestbook","stated":{"on":"2026-12-16","say":"Guestbook first"}}|'
edit b 's|{"service":"app","usual":"guestbook"}|{"service":"app","usual":"admin","stated":{"on":"2026-12-16","say":"Admin first"}}|
1i\
{"service":"app","page":"admin","label":"Admin","purpose":"admin","path":"/admin"}
'
record rival-usual
# two different pages at the same sorted slot, between api and guestbook
edit a '1a\
{"service":"app","page":"docs","label":"Docs","purpose":"app","path":"/docs"}
'
edit b '1a\
{"service":"app","page":"faq","label":"FAQ","purpose":"app","path":"/faq"}
'
record same-slot-additions
# two different pages at different sorted slots
edit a '1i\
{"service":"app","page":"admin","label":"Admin","purpose":"admin","path":"/admin"}
'
edit b '2a\
{"service":"app","page":"orders","label":"Orders","purpose":"admin","path":"/orders"}
'
record different-slot-additions
# a moves a page's path, b states the usual page
edit a 's|"path":"/api"|"path":"/v2/api"|'
edit b 's|{"service":"app","usual":"guestbook"}|{"service":"app","usual":"api","stated":{"on":"2026-12-16","say":"API first"}}|'
record path-move-and-usual
