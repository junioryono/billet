# billetlint — billet's own analyzers

A `go/analysis` multichecker for rules golangci-lint cannot express, in its own Go module (`tools/lint/go.mod`) so `golang.org/x/tools/go/analysis` never becomes a dependency of the billet binary. billet ships as one static binary with four direct dependencies; carrying an analysis framework into it for a CI gate would be the tail wagging the dog.

## Running it

```bash
scripts/gates/lint-custom.sh          # builds the binary and runs it, then runs the analyzers' own tests
```

Or by hand, from the repository root:

```bash
(cd tools/lint && go build -o /tmp/billetlint ./cmd/billetlint)
/tmp/billetlint -forksafe -parallelshared -rawsql ./... 2>&1
```

Diagnostics go to **stderr** (standard `go/analysis` behaviour), so pipe with `2>&1` when grepping.

**The analyzers' own tests are not reached by `go test ./...` from the root**, because this is a nested module. `scripts/gates/lint-custom.sh` runs them, and so does CI. Without that step an analyzer could silently stop detecting anything and still report zero violations — which reads exactly like a clean tree, and is the failure this whole directory is arranged against.

## Suppression

`billetlint` is its own binary and has no access to golangci-lint's `//nolint` machinery, so it has its own directive, on the flagged line or the line directly above it:

```go
//billet:ignore parallelshared // guarded by mu, which the analyzer cannot see
results[name] = out
```

**A reason is mandatory.** A bare `//billet:ignore parallelshared` is itself reported, exactly as `nolintlint` rejects a bare `//nolint`. So "0 violations" means "0 *unexplained* violations", which is the only version of that sentence worth gating on.

**An unused directive is reported too**, which is the rule `.golangci.yml` already sets for `nolintlint` (`allow-unused: false`). A directive that suppresses nothing today is a standing licence for whatever lands on that line next, carrying a reason written for something else. Deleting a stale one costs nothing; keeping it costs the guarantee.

**A directive is placed by its physical line.** A `//line` directive does not move it: the line a directive covers is the one it is written on or above in the file, never the line a directive remaps it to.

**A trailing directive covers only its own line.** The "line below" rule applies to a directive alone on its line, where the intent is unambiguous — reaching further would silence a finding nobody wrote a reason for, which is the exact failure the mandatory reason exists to prevent.

## Analyzers

### `parallelshared`

Reports state a **parallel subtest writes** and its **parent test owns**.

`paralleltest` and `tparallel` are both disabled in `.golangci.yml`, and the reason is written there: what decides whether a test is safe is not *whether* it calls `t.Parallel()` but what it **shares** with its neighbours. Neither of those linters models what a parallel closure mutates.

The hazard is not a failed assertion. Two parallel subtests writing one map is `fatal error: concurrent map writes`, which **aborts the test binary** and reports every unrelated test in the package as failed — so the symptom points anywhere but the cause.

Parallelism is detected through an exported analysis **Fact**, so a subtest that inherits it from a harness (`newFixture(t)` calling `t.Parallel()` itself) is covered, and a helper added later is picked up with no change to the analyzer. Nothing at the call site says "parallel", which is exactly why a review rule does not catch this.

Writes include assignment, `++`/`--`, `delete` and `clear` — the last two being writes the runtime performs on the caller's behalf that look nothing like assignments — and are followed through a helper closure the enclosing test declared, because `record := func(k string) { results[k] = … }` writes the parent's map just as surely as an inline assignment.

**Deliberately out of scope**, because including any of it would guarantee false positives:

- **Package-level state.** Sharing it under a mutex is legitimate and lock discipline is not statically decidable.
- **Anything declared inside a `for` or `range`.** Go 1.22 gives each iteration its own copy, so the table-driven pattern shares nothing.
- **Writes through a pointer handed to another function**, and `go func(){}` inside a test body. That is the race detector's job.
- **Reads.** Two parallel subtests reading one map is fine.

### `forksafe`

Reports a test that **writes an executable without holding `syscall.ForkLock`**.

Between the open and the close of `os.WriteFile`, a fork in any other parallel test inherits the write descriptor, and until that child execs, exec of the file fails with ETXTBSY, "text file busy" (Go issue 22315). A shell that meets it on a shebang answers 126; one that meets it on a command name carries on down `PATH` to the real binary, so the test fails for nothing or passes against something else. `syscall`'s forkExec, which every `os/exec` start goes through, holds `syscall.ForkLock` while it creates the child, so a write made under that lock is copied by no such child. Every package whose tests write an executable does it through its own `forkSafeWriteFile` (`forksafe_test.go` or `forksafe_ext_test.go`), or under the same lock taken inline in the plain shape below, and main's CI run 46410429126 (2026-11-30) failed on a test that did not (#995).

In `_test.go` files (by the file's own name, not a `//line` directive's), it reports a call to `os.WriteFile` or `os.OpenFile`, or to `os.Root`'s methods of those names, resolved by type, when:

- its mode is a constant with any execute bit set (`0o700`, `0o610`, `0o601`, `os.ModePerm`, `fs.FileMode(0o755)`);
- its mode is **not a constant**, or not an argument of its own (`os.WriteFile(args())`), because a helper that takes the mode as a parameter is how a bare executable write hides (46 `0o755` writes in `internal/ops/host` and `scripts/` did), and could-not-tell is never safe;
- either function is **taken as a value**, because its mode is then chosen wherever it is called.

An `os.OpenFile` whose constant flags are read-only (no write access in `O_ACCMODE`, read as a signed int) makes no write descriptor and is not reported, whatever its mode. A method expression, `(*os.Root).OpenFile(root, …)`, passes the receiver first, and the flags and the mode are read one argument along. A diagnostic on an `os.Root` method names it as one and advises holding the lock around that call, because a path-based helper would write relative to the working directory instead of inside the root.

**The exemption is the lock, not a name.** A write passes when its innermost enclosing function has called `syscall.ForkLock.Lock()` in an earlier top-level statement with no top-level `syscall.ForkLock.Unlock()` since (a deferred Unlock leaves it held). So `forkSafeWriteFile` passes because it locks, a helper of that name that forgot to lock is reported, and a stub writer of another name that locks, writes and unlocks passes.

**Only the plain shape is credited, in order.** The function holds the lock from a top-level `Lock()` until a top-level `Unlock()`, or until any other top-level statement that mentions `syscall.ForkLock`, in a closure it declares or calls included, and never in a function with a `goto`. An `Unlock()` inside an `if`, the lock through an alias or a closure invoked on the spot, an `RLock()`, or a jump over the `Lock()` would each need a proof about which paths run, so each ends the hold or prevents it. A subtest declared after the write and its `Unlock()`, locking for itself, takes nothing from the write before it, and a `goto` in it does not count against its parent, since a jump cannot leave its function.

**Any other mention of the lock is reported where it is.** An alias taken in one function can release the lock in another: `unlock := syscall.ForkLock.Unlock`, `mu := &syscall.ForkLock` or `var l sync.Locker = &syscall.ForkLock`, captured by a closure that locks plainly and unlocks through it, or taken at package level. The closure's own mentions are plain, so every mention of `syscall.ForkLock` in a test file that is not one of the plain statements is itself a diagnostic. An `Unlock()` is plain only as the one release of its own function's top-level `Lock()`: one in a closure that took no lock, `release := func() { syscall.ForkLock.Unlock() }`, releases its caller's, and a second release of one `Lock()` (a deferred `Unlock()` and a plain one) releases whoever holds the lock when the defer runs. A `Lock()` taken twice deadlocks, and in a function with a `goto` of its own a jump can skip the `Lock()`, so neither is plain either. Every lock in billet's tests takes the plain shape, so this costs nothing.

**When the write runs, not where it is written.** A function literal is its own function, because a closure handed to `t.Cleanup` or a goroutine runs after its parent's lock is gone. A write that is itself the call of a `go` or `defer` statement is never under the lock either: the goroutine may start after the `Unlock()`, and a deferred write runs after a `defer syscall.ForkLock.Unlock()` declared later.

**Never call `forkSafeWriteFile` while holding `syscall.ForkLock`.** The lock is not reentrant, so the test deadlocks. A function that already locks inline writes with `os.WriteFile` under it.

In a package with a `forkSafeWriteFile`, a helper that takes the mode from its caller writes through it. In one without, a helper that writes data with a variable mode refuses an execute bit at run time and carries `//billet:ignore forksafe // <why>` naming that refusal.

**Deliberately out of scope:**

- Files other than `_test.go` ones, and generated files.
- A data-mode write over a file already made executable, such as `os.WriteFile(path, body, 0o600)` over a stub: the mode applies only when the file is created, so the descriptor is open on an executable all the same. Telling that apart means following a path from one call to another; a test that rewrites a stub writes it through `forkSafeWriteFile` again.
- `os.Create` followed by `os.Chmod`, and `os.CopyFS` of an executable. The same race holds, nothing in billet's tests does it, and following a path from the write to the chmod is not this analyzer.
- A lock released by a helper the locking function calls. The analyzer reads one function at a time, and no billet helper unlocks for its caller.
- Whether an `os.OpenFile` under the lock keeps it until `Close`. The fix it points to is `forkSafeWriteFile`, which cannot get that wrong.
- A raw or native fork that does not take `syscall.ForkLock`.

### `rawsql`

Reports a call that **executes SQL from Go** rather than from a named query file.

All of billet's ledger SQL lives in `internal/state/queries/*.sql`, is compiled by sqlc into `internal/state/ledgerdb`, and is reached through `state.ReadQueries` / `state.WriteQueries`. That is what puts every statement under the guards on that directory — prepared against a real migrated ledger (the only thing that catches an `ON CONFLICT` whose unique index a migration removed, because sqlc models no indexes), classified read-or-write from its own first keyword, checked for a wildcard projection, checked for a byte that would corrupt sqlc's parameter rewriting. A statement written in Go is under none of it.

**Why types rather than a grep.** The only door to the ledger is `database/sql`, so watching that door is sound — but its method names are ordinary English. `url.URL.Query` exists, this repository calls it in several places, and deciding from a name alone means either false positives (which get a gate deleted) or a hand-maintained exception list (which goes stale silently). So a call counts when the callee is a method with one of `database/sql`'s statement-executing names **and** a signature matching `database/sql`'s: an optional leading `context.Context`, then a `string`, then optionally variadic arguments, returning one of `sql.Result`, `*sql.Rows`, `*sql.Row`, `*sql.Stmt`. Matching the **signature** rather than the receiver is what makes a hand-rolled wrapper interface covered instead of an escape hatch; matching the **results** is what keeps every unrelated `Query` method quiet.

**Default-deny across the module, with no scope list and no flag.** A new package that reaches the ledger is refused rather than silently admitted. It could be written that way because the conversions came first: `internal/alloc` and `internal/rollout` were generated before this was turned on, so it arrives with zero unexplained violations rather than a backlog.

**Deliberately out of scope:**

- `_test.go` files. The same exemption `depguard`'s `ledgerwriters` rule already makes, for the same reason: the invariant is about what a transaction does in a deployment, and a test binary is not that. `internal/state`'s own tests assert things about the ledger's schema that can only be asked directly.
- Generated files, as `go/ast` reports them. `internal/state/ledgerdb` **is** the compiled query set; its statements are the `.sql` files.

The sites in `internal/state` that are exempt by directive are each listed in the allowlist table in `internal/state/queries/README.md` — and `TestTheAllowlistTableNamesEveryRawStatement` compares the table against the directives in both directions, because two records of one fact drift.
