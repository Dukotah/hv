# respond fixtures

`permission.txt`, `form-above-box.txt`, `idle.txt`, `idle-typed.txt` and
`working.txt` are copied VERBATIM from tuios.dev/harness's own screen corpus
(`testdata/screens/claude-code-*.txt`, MIT). Their headers record whether each
one was measured off a real Claude Code or derived from herdr's manifest, and
copying them unchanged is the point: peek is tested against the same screens the
manifest rules were written against, so a rule that rots fails here too.

`trust-folder.txt` and `plan-mode.txt` are hv's own, written against the layouts
quoted in `claude-code.toml`'s comments. They exist because the copied corpus has
no two-option menu, and a two-option menu is the case the approve_always guard
exists for: with no "Yes, ..." option on the screen the answer must not be
offered, rather than pressing 2 for "No".

The loader (`screens_test.go`) drops the `#` header and the `---` separator, so
a fixture is the screen exactly as a pane would render it.

`at-menu.txt` is a copy of `internal/fleet/testdata/screens/claude-code-2.1.325-at-menu.txt`,
measured on Claude Code 2.1.325 with the @-mention menu open (issue #33).

`trust-folder-2.1.354.txt` is measured: Claude Code 2.1.354's folder-trust
dialog, started by hv in a new folder and read with `hv peek` (issue #37). Its
options carry no numbers, so it is read by `CursorMenu`, not `ParseOptions`.
`idle-nocolor-2.1.354.txt` is the same agent once the folder was trusted, under
`NO_COLOR=1`: its placeholder is drawn with no styling at all (issue #66).
