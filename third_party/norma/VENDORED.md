# Vendored Norma (local patch)

Copy of `github.com/BaaRai/Norma v0.4.8` (the fork ARTEX already pinned via
`replace`), vendored so ARTEX can patch it. Upstream license retained.

Local changes (search for "ARTEX patch"):

- `tool/task.go` `shellCmd()`: on Windows the Bash tool runs **Git Bash**
  (`bash -c`) when available instead of Windows PowerShell 5.1, so commands use
  bash syntax, matching the bash grammar ARTEX's interception/target gate
  parses. Never uses `System32\bash.exe` (the WSL launcher).
  Override with `NORMA_SHELL=powershell`, or set it to a bash executable path.
- `tool/task.go` `ShellKind()`: exported so the host can describe the shell.
- `compaction/compaction.go` `Config.MicroMinFreeFraction`: MicroCompact only
  rewrites history when it frees at least that share of the context, so a
  provider's prefix cache is invalidated in a few large batches rather than on
  every turn. 0 keeps upstream behaviour; ARTEX sets 0.3.
- `tool/helpers.go` `Capture`: a spilled result keeps a 60% head AND a 40% tail
  around the (unchanged) `<persisted-output>` notice, instead of the head only,
  because tools print their summary or error last.
- `compaction` `Config.ExtraCompactableTools` / `Config.SummaryPrompt` and
  `ProviderSummarizerWithPrompt` (wired in `agentcore.go`): the host can let
  MicroCompact clear its own re-fetchable tools' results, and replace the
  coding-oriented summary instructions. Empty values keep upstream behaviour.
- `agentcore.Session.Seed(msgs)`: start a session from an in-memory history
  (like Resume without the transcript file); ARTEX carries a planner round into
  the next one with it.

To update Norma: re-copy the new version here and re-apply the patch.
