# When Codex cannot review: Gemini 4 Neon through `agy`

Codex refuses every review once its plan's usage limit is reached, until the date it names (it did on 2026-12-05, until 2026-12-09). The commit review does not stop for that: Gemini 4 Neon, run through Google's Antigravity CLI (`agy`), takes Codex's place for every round Codex would have run. Everything else about the review stays: the fresh Opus reader beside it, the specialized reviewers in `.claude/agents/` where they apply, validating every finding yourself, and the bar of no open P0 or P1. When `agy` refuses for its own quota, the Opus reviews go ahead alone; no other model stands in.

## Measured on 2026-12-05 (agy 1.5.25)

- Neon runs through `agy`, not through the Gemini CLI: the Gemini CLI's own settings page says it has not been optimized for Gemini 4 Neon and points to Antigravity. The models need a paid Google AI plan (Pro, Ultra or Enterprise); `agy models` lists `gemini-4-neon-high` and `gemini-4-neon-xhigh` once signed in.
- `agy` signs in only from a real terminal (`agy` with no arguments opens a browser). The `!` prefix and a background shell have no TTY, so a person runs that once on the machine.
- In headless print mode (`-p`) with `--mode plan`, any tool not on an allow list is denied automatically, with no prompt: without `read_file` allowed, a review produced nothing and reported `{"action":"read_file"}` in `denied_actions`. With read tools allowed, a small review finished in 85 s with `denied_actions` null.
- Plan mode runs no shell command, so the reviewer cannot run `git`. Give it the diff as a file.
- Its workspace is the current directory: run it from the worktree's root, and add the directory holding the diff with `--add-dir`.

## The command

```bash
git diff <base>..HEAD > "$SCRATCH/review-<topic>.diff"      # and put `git log --oneline <base>..HEAD` in the prompt

~/.local/bin/agy -p "ADVERSARIAL COMMIT REVIEW. Do not run shell commands, build, test or edit; read only.
  The diff is $SCRATCH/review-<topic>.diff; read the full files it touches.
  <SCOPE, the MODEL, KNOWN AND NOT FIXED and the ATTACK LIST, exactly as for Codex>
  Grade P0 to P3, each with what breaks, why and a concrete fix. Cite file:line." \
  --model gemini-4-neon-high --mode plan --output-format json --print-timeout 1500s \
  --add-dir "$SCRATCH" \
  --settings '{"permissions":{"allow":["read_file(*)","list_dir(*)","grep_search(*)","find_by_name(*)","view_file(*)"]}}' \
  < /dev/null > "$SCRATCH/neon-<topic>.json"
```

Run it in the background and wait for the notification, as with Codex. Use `gemini-4-neon-xhigh` for the hardest reviews.

## Reading it

`jq -r '.status, .response' neon-<topic>.json` and `jq -c .denied_actions neon-<topic>.json`. The review happened only when `.status` is `SUCCESS`, `.response` is not empty and `.denied_actions` is null. Anything else is no review: fix the prompt or the allow list and run it again. The allow list holds read tools only. Never allow a shell or edit tool, and never pass `--dangerously-skip-permissions`: the reviewer reads code it is asked to distrust.
