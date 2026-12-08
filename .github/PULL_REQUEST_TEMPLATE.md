## What and why

<!-- What this changes and the reason. Link the issue: Closes #N -->

## How I verified it

<!-- Paste the commands you ran and their results. Say what you could NOT
verify (for example Windows runtime behaviour from Linux). -->

```
gofmt -l cmd internal
go vet ./...
go test ./...
```

## Checklist

- [ ] One logical change; no unrelated reformatting or renames
- [ ] Tests added or updated (a bug fix has a test that failed before it)
- [ ] `docs/HV.md` updated for user-visible changes
- [ ] No invariant in AGENTS.md weakened
- [ ] If an agent wrote this, it is named here: <!-- e.g. Claude Code, Codex -->
