# An app version's words as this package reads them

One line per sentence; its `Test*` is in `version_words_test.go`.

- VW-OPS — Each reader of an app version's status answers each of Zerops' thirteen words, and a word it adds later, as `testdata/version_words.json` stores it. Breaks: two readers disagree whether a build failed, runs or was cancelled, and a failed build is waited for until the bound.
