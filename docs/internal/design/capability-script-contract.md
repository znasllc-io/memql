---
title: Capability-script contract
audience: internal
status: historical
area: design
sinceVersion: 0.12.0
owner: znas
---

# Capability-script contract

> Historical: shipped in 0.12.0; kept for rationale.

**Status:** accepted · **Epic:** [#2212](https://github.com/znasllc-io/memql/issues/2212) · **Issue:** [#2221](https://github.com/znasllc-io/memql/issues/2221) (I14)
**Companion:** [`dsl-behavioral-constructs-adr.md`](./dsl-behavioral-constructs-adr.md) · the execution model in the DSL-bundle repo's `DEVOPS_DSL_BUNDLE_HANDOFF.md` (a sibling repo, not this one)

A **capability script** is the deterministic shell backend behind a DSL
`action`. The same script must run **identically** when invoked by the action
executor and when invoked by a human at a terminal. This document is the
contract that makes that true. It is the hardened successor to the
function-based-shell convention in `CLAUDE.md` ("Makefile + shell-script
convention") — that convention still holds (function-based, `set -euo
pipefail`, `main()` last); this adds the I/O and determinism rules a script
needs to be machine-driven.

## Why

The deployment bundle (Phase 3) expresses ops as `action` + `logic` +
`automation`. Per the ADR call-graph: **logic decides, automations
orchestrate, actions touch the world.** A capability script *is the world-touch*
— it must therefore carry **no decisions** of its own (those belong in `logic`),
must be **replayable** (idempotent), and must speak a **structured protocol** so
the executor can drive it and record its result without scraping human prose.

## The seven rules

1. **Single responsibility.** One script = one capability (`k3d.up`,
   `overlay.pinDigests`, `deploy.gate`). If it does two separable things, it is
   two capabilities. No "do everything" entrypoints.

2. **Idempotent.** Running it twice on the same input converges to the same
   state and the second run is a safe no-op. Report whether anything actually
   changed via `changed` (see the result schema) — never *assume* a fresh
   state.

3. **Non-interactive.** It MUST NOT block on a terminal: no `read -p`, no
   interactive confirmation prompts, no `select`, no "press any key". A run with
   stdin closed (`</dev/null`) must complete or fail cleanly. Confirmation for
   destructive operations is an **explicit parameter** (`--confirm=<phrase>`),
   not a prompt — see `cap_confirm_or_die`.

4. **Structured params in.** Inputs arrive, in precedence order:
   `--name=value` flags  >  a JSON object on **stdin** (opt-in via
   `--params-stdin`)  >  documented defaults. `cap_param` reads **no**
   environment tier of its own; a script conventionally computes its
   default from an env var (`cap_param name "${ENV:-fallback}"`), so env
   feeds the default slot rather than being a separate tier. The executor
   prefers stdin JSON; humans prefer flags/env. There are no
   positional arguments. The `cap_spec_param` declarations ARE the accepted
   flag surface: a flag not declared by the script (and not one of the meta
   flags `--help` / `--print-spec` / `--params-stdin`) is rejected with
   exit 2 + a failure envelope, so a typoed flag can never silently fall
   through to a default (#2508). Stdin params are buffered **once**, in the
   parent shell, at `cap_parse_flags` (or `cap_init` under the
   `CAP_PARAMS_STDIN` env opt-in) -- a multi-key JSON object resolves every
   key, regardless of how many `cap_param` reads follow (#2508).

   **Booleans have one spelling and one reader (#4629 / #4631).** A bare
   `--dryRun` and `--dryRun=true` resolve to the SAME value, `"true"`; `"1"`,
   `"yes"`, `"y"` and `"on"` are accepted as truthy too (case-insensitively),
   and `""` / `"false"` / `"0"` / `"no"` / `"n"` / `"off"` as falsey. Anything
   else is **refused** with exit 2 rather than guessed, because a reader cannot
   know a flag's polarity — `--dryRun` is safe when true, `--purgeKeyVault` is
   safe when false — so there is no default for a typo that fails closed in
   both directions.

   `cap_bool <name> [default]` (branch form) and `cap_bool_str <name>
   [default]` (value form) are the **only** sanctioned readers. A boolean guard
   must fail **closed**, and a hand-rolled `[[ "$DRY_RUN" == "true" ]]` is what
   made one fail open: the parser wrote `"1"`, every consumer tested `"true"`,
   and `scripts/release/release-engine.sh --dryRun` published a public GitHub
   release while its own `--help` said it would create nothing. The rule is
   enforced, not merely stated —
   `TestNoCapabilityScriptHandRollsABooleanComparison` fails the build on any
   capability script that compares a `cap_param` result to a boolean literal,
   and `TestCapBoolPairsParserAndConsumer` drives the parser and a consumer
   **together**, which is the pairing whose absence let the original defect sit
   behind a green gate.

   **`cap_flag` is not a boolean reader.** It returns the raw parsed value, and
   `"false"` is a non-empty string, so a boolean read through it and tested
   with `-n` takes `--x=false` as true. Thirteen scripts read booleans that
   way (and `seed-secrets.sh` one through `cap_param`). Measured by the
   regression tests: `normalize-node-ids.sh --apply=false
   --confirm=normalize-node-ids` rewrote stored ids, `k3d/down.sh
   --purge=false` purged, `--local=false` passed the gates of the three
   credential scripts on to `kubectl`, against whatever context it pointed
   at, and `verify-frontdoor.sh` waived strictness for `--report-only=false`,
   the exact argv the capability step renders for `reportOnly: false`. Read
   from the code: `bringup.sh --clean=false` took the clean-slate path that
   deletes the cluster and its database. `cap_flag` reads no stdin either, so
   the same param arriving in a JSON params object was silently ignored. It
   answers one question: whether a VALUE param arrived as a flag (`--revision`
   given explicitly), beside the `cap_param` read that resolves that param.

   - **Declare a boolean as one.** Its `cap_spec_param` description says so in
     a parenthetical: `"(flag)"`, `"(flag; default: report only)"`. A declared
     flag is read only with `cap_bool` / `cap_bool_str`.
   - **Hold a flag that feeds `-n` tests or a `${X:+--x}` pass-through as
     `""` or `"1"`**: `if cap_bool purge; then purge=1; else purge=""; fi`.
     The read runs in the script's own shell, so a refusal stops the script
     there with its own message, and every existing emptiness test stays
     correct. Read every boolean at the top of `main`, before any side
     effect, so a mistyped value is refused before anything changes.
   - **`cap_bool_str` is only ever the whole right-hand side of a plain
     assignment.** `local X="$(cap_bool_str ...)"`, `export`, a `[[ ]]` test
     and an argument position all discard the substitution's exit 2, so a
     typo reads as false (measured on bash 3.2.57 and 5.3.15). Its value is
     `"true"` or `"false"`, so it is compared, never tested for emptiness.
     The refusal is also written to stderr, the one stream a substitution
     does not capture.
   - **A Makefile forwards a boolean variable's VALUE**, as
     `$${PURGE:+--purge="$${PURGE}"}`, in every recipe that runs one of this
     repo's scripts. A bare `$${PURGE:+--purge}` turned `make down PURGE=0`
     into `--purge`, and `make release ALLOW_OVERWRITE=0` into permission to
     overwrite a write-once release tag. A script that parses its own flags
     (`scripts/release/release.sh`, `tag-submodules.sh`) reads the value with
     `scripts/lib/bool_flag.sh`, which `TestBoolFlagAgreesWithCapBool` holds
     to `cap_bool`'s answers, value for value.

   `TestCapabilityScriptsReadBooleansWithCapBool` enforces the first three
   (rules in `booleanReadFindings`, each with a fixture in
   `TestBooleanReadFindingsCatchEachShape`), and
   `TestRecipesForwardBooleanValues` the fourth. The library holds itself to
   the same rule: `--params-stdin=false` reads no stdin.

5. **Structured result out.** On **stdout**, the script emits **exactly one**
   JSON envelope (its result) and **nothing else**. All human-readable logging
   goes to **stderr**. This is the rule that lets one stream feed a machine and
   the other a human at the same time.

6. **Honest exit codes.** `0` = success. Non-zero = failure, and the code is
   meaningful and stable (see the standard codes). The exit code and the
   envelope's `ok`/`error` always agree.

7. **No decisions inside.** The script does not branch on *which environment*,
   *whether the gate is green*, *what the next version is*, or *who is allowed*.
   It takes already-decided inputs and executes. Environment/policy/version/role
   decisions live in DSL `logic`; the script is told what to do. (A script may
   still branch on *mechanics* — "does this resource already exist? then skip" —
   that is idempotency, rule 2, not a decision.)

## Result envelope

A single line of JSON on stdout:

```json
{
  "ok": true,
  "capability": "k3d.down",
  "changed": true,
  "result": { "cluster": "memql", "deleted": true },
  "error": null
}
```

On failure:

```json
{
  "ok": false,
  "capability": "k3d.down",
  "changed": false,
  "result": {},
  "error": { "code": 2, "message": "missing required parameter: cluster" }
}
```

| field        | type            | meaning                                                        |
|--------------|-----------------|----------------------------------------------------------------|
| `ok`         | bool            | success; always equals `exit == 0`                             |
| `capability` | string          | the capability id (matches `cap_init`)                         |
| `changed`    | bool            | did this run mutate state (idempotency signal)                 |
| `result`     | object          | capability-specific fields (digests, paths, counts, …)         |
| `error`      | null \| object  | `{ "code": <exit-code>, "message": <string> }` on failure      |

The action executor records `result` into the deployment record; the **gate**
verifies the outcome (ADR: "pin the procedure, capture the variance"). Outputs
that legitimately vary (image `@sha256`, live metrics) belong in `result`, not
in the exit code.

### `result.reason` -- one reserved key (memql#5029)

`result.reason` is the script's own sentence for **why a verify over this
step's result will not hold**. It is the one reserved key in an otherwise
capability-specific object, and it exists because of a gap the envelope
otherwise cannot express.

A script that completes its work but cannot assert the OUTCOME exits 0 with
`error: null` -- `cap_ok` has no other shape, and the outcome belongs in
`result` by the rule directly above. So when the graph's `verify` then fails,
the executor has nothing to print but the predicate: `k3d.up` ended on its own
`Bootstrap complete` banner and the only line saying otherwise was
`result.workloadsReady did not satisfy resultTrue` -- a JSON path where a
diagnosis belongs, naming the workloads, which were not the fault.

Rules:

- **Optional, and ABSENT rather than empty.** A script with nothing to say sets
  nothing, so "no reason recorded" stays distinguishable from "the reason is
  blank". `describeVerify` still covers every script that sets none.
- **It is not an error.** A real `error` outranks it, so a script that fails
  properly is unaffected. It is only read on the failing branch of a verify.
- **It does not change the exit code.** A script that should fail must still
  `cap_fail`; `reason` is for the deliberate exit-0-but-unverified case, not a
  way to report a failure quietly.

## Standard exit codes

| code | meaning                                                        |
|------|----------------------------------------------------------------|
| 0    | success                                                        |
| 1    | generic / unexpected failure (the `set -e` abort default, and a run that ends without a result) |
| 2    | bad invocation: missing/invalid/unknown parameter              |
| 3    | refused: required confirmation not provided                    |
| 4    | precondition failed (a required tool/resource is absent)       |
| 5    | operation failed (the underlying command/effect failed)        |

Codes ≥ 2 are reserved meanings; capabilities may use higher codes for
domain-specific failures, but must keep them stable and documented in the
script header.

## The shared runtime: `scripts/lib/capability.sh`

Every capability script sources `scripts/lib/capability.sh`, which implements
the protocol so individual scripts stay focused:

```bash
#!/usr/bin/env bash
set -euo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lib/capability.sh"

cap_init "k3d.down" "Tear down the local k3d cluster."
cap_spec_param "cluster" "k3d cluster name" "MEMQL_K3D_CLUSTER"
cap_spec_param "purge"   "also purge the kubeconfig context (flag)" ""

function main() {
  cap_handle_meta "$@"          # --help / --print-spec short-circuit
  cap_parse_flags "$@"          # --name=value / --name into CAP_ARG_*
  local cluster purge
  cluster="$(cap_param cluster "${MEMQL_K3D_CLUSTER:-memql}")"
  if cap_bool purge; then purge=1; else purge=""; fi   # never cap_flag

  if cluster_exists "$cluster"; then
    delete_cluster "$cluster"   # logs go to stderr via cap_info
    cap_changed
    cap_result_set_raw deleted true
  else
    cap_info "cluster '$cluster' absent — nothing to delete"
    cap_result_set_raw deleted false
  fi
  cap_result_set cluster "$cluster"
  cap_ok
}
main "$@"
```

Key helpers (full reference in the file header):

| helper                          | purpose                                                   |
|---------------------------------|-----------------------------------------------------------|
| `cap_init <id> <summary>`       | declare the capability + install the result-guarantee trap |
| `cap_spec_param <n> <d>`        | declare a param: the accepted flag surface + `--print-spec` / `--help` |
| `cap_handle_meta "$@"`          | handle `--help` / `--print-spec` and exit                 |
| `cap_parse_flags "$@"`          | parse `--k=v` / `--k` into `CAP_ARG_*`; undeclared flags exit 2; buffers stdin params once |
| `cap_param <name> [default]`    | resolve a value param (flag > stdin JSON > default)       |
| `cap_bool <name> [default]`     | branch on a boolean param; refuses a non-boolean (exit 2) |
| `cap_bool_str <name> [default]` | a boolean as `true` / `false`, in a plain assignment only |
| `cap_flag <name>`               | the RAW `--name` flag value: a presence probe for a value param, never a boolean |
| `cap_require <name> <value>`    | fail (exit 2) when a required param is empty              |
| `cap_confirm_or_die <got> <exp>`| non-interactive replacement for a `read -p` confirmation  |
| `cap_info/cap_warn/cap_error`   | human logging — **to stderr**                            |
| `cap_progress <label> [<done> <total>]` | one structured progress line — **to stderr** (see below) |
| `cap_result_set <k> <strval>`   | add a string field to `result`                            |
| `cap_result_set_raw <k> <json>` | add a number/bool/object field to `result`                |
| `cap_changed`                   | mark that this run mutated state                          |
| `cap_ok [rawjson]`              | emit the success envelope + exit 0                        |
| `cap_fail <code> <message>`     | emit the failure envelope + exit `<code>`                 |
| `cap_envelope_error_message <envelope> <fallback>` | the `error.message` of an envelope another capability printed, whole (jq, or the library's own decoding without it), else `<fallback>` |

The library installs an `EXIT` trap so that **even an uncaught `set -e` abort
emits a failure envelope** — there is no silent death. Success paths must call
`cap_ok` explicitly, and the trap holds them to it: a run that ends with status
0 but never emitted an envelope is reported as a failure (`error.code` 1) and
its exit is forced to 1. Stock macOS bash 3.2 is why that matters: under
`set -e` it ends a script that hits a fatal expansion error (an unbound
variable, a bad substitution such as `${x,,}`) with the status of the last
command that ran, almost always 0, where bash 4+ exits 1. Trusting that 0 made
those deaths report nothing at all.

A script that needs `EXIT` cleanup of its own composes it with the guarantee
rather than replacing it, through a handler that hands `_cap_on_exit` the
script's own status: capture `$?` as the handler's first statement, turn
errexit off (`set +e`), and restore the status with `(exit "$rc")` immediately
before calling `_cap_on_exit` (`_install_on_exit` in
`scripts/install/install-binary.sh`). Without the `set +e`, `(exit "$rc")` is
itself a failing command on every abort and errexit abandons the handler there.
An inline `trap 'cleanup; _cap_on_exit' EXIT` hands `_cap_on_exit` cleanup's
status instead. `_cap_on_exit` may exit, so nothing after it in a handler is
sure to run. Replacing the trap with a cleanup of its own
(`trap 'rm -rf "$WORK"' EXIT`) or clearing it (`trap - EXIT`) drops the
guarantee: from that line on, an abort reaches the caller with nothing on
stdout. Only an `EXIT` handler may clear the trap, to stop itself running
twice.

### Progress lines: `cap_progress`

A long capability (creating a cluster, building images) can say where it has
got to without breaking the stdout rule. `cap_progress` writes exactly one line
to **stderr**:

```text
::memql-progress:: <done>/<total> <label>      cap_progress "Starting services" 5 9
::memql-progress:: - <label>                   cap_progress "Installing ArgoCD"
```

- `<label>` is short, sentence case, in the operator's words — it is shown as
  the status line under a progress bar ("Starting services 5 of 9").
- `<done>` and `<total>` are whole numbers counting the phase's **own** units
  (services, images), not the whole step. Pass both or neither; a malformed
  count is dropped and the label still reported, because reporting progress
  must never fail a capability. A count with leading zeros is read as decimal.
- The editor reads a count as filling what is left of the step from the moment
  the phase began (the time already spent is kept), and holds the bar where it
  is if a new phase starts lower -- so a step may report several counted
  phases in turn ("Building images", then "Importing images").
- The line is **not a log line**. The editor's runner
  (`editors/vscode/src/install/runner.ts`) recognises the prefix, turns the line
  into a `stepPhase` event and keeps it out of the step's log, its saved failure
  output and the run record. A human at a terminal simply sees it.
- It is advisory. Nothing verifies against it and nothing may depend on it: the
  result envelope stays the only statement of what a capability did.

## Capability descriptor (`--print-spec`)

Every script answers `--print-spec` with a machine-readable descriptor — the
surface registry (I13) and the action executor use it to discover params:

```json
{ "capability": "k3d.down", "summary": "Tear down the local k3d cluster.",
  "params": [ {"name":"cluster","description":"k3d cluster name"},
              {"name":"purge","description":"also purge the kubeconfig context (flag)"} ] }
```

The descriptor carries NO per-param `env` field (#2378): `cap_param` resolves
flag > stdin JSON > default only. A script that wants an env-tuned value passes
it as the DEFAULT (`cap_param name "${MEMQL_X:-fallback}"`), which keeps the
caller-visible contract purely parametric.

## How the action executor drives a capability

The `cockpit/runner` surface (I13) resolves a DSL `action` to its capability
script and runs it; `component/deploycontrol`'s `Executor` is the in-process
seam for the Go side. The drive sequence:

1. Render the action's `argTemplate` / params into a JSON object.
2. Invoke `script --params-stdin` with that JSON on stdin (or expand to flags).
3. Capture **stdout** → parse the single JSON envelope; **stderr** → logs.
4. Trust the **exit code**: non-zero ⇒ failure, surface `error.message`.
5. Record `result` into the deployment record (mutation); the gate verifies.

Because logs are on stderr and the result is the only thing on stdout, the
executor never has to scrape prose, and a human running the same command sees
the logs inline and can `| jq` the result.

## Conformance

`scripts/lib/capability_contract_test.go` (`go test ./scripts/lib/`) statically
and dynamically enforces the contract on every capability script (those that
source `capability.sh`):

- sources `scripts/lib/capability.sh`;
- calls `cap_init`;
- contains **no interactive prompt** (`read -p` / `read -rp` / `select`);
- answers `--print-spec` with a valid descriptor whose `capability` matches
  `cap_init`;
- runs cleanly with stdin closed (no blocking);
- rejects an undeclared flag with exit 2 + a failure envelope whose
  `error.code` is 2 (#2508);
- resolves every key of a multi-key stdin-JSON params object -- stdin is
  buffered once in the parent shell, never re-read per `cap_param` (#2508);
- `cap_progress` writes its one line to stderr and nothing to stdout, in both
  shapes, and never fails the script on a malformed count;
- a run that ends with status 0 without calling `cap_ok` or `cap_fail` exits 1
  with exactly one failure envelope, under any bash, and so does a script
  killed by an expansion error under bash 3.2 where one is available (the
  `bash32-smoke` CI lane runs that case under the real interpreter);
- every `EXIT` trap a capability script installs reaches `_cap_on_exit`: one
  that composes it with cleanup hands it the script's own status, with errexit
  off, and one that replaces or clears it is refused
  (`TestCapabilityTrapsHandCapOnExitTheRealStatus`);
- every boolean param is read with `cap_bool` / `cap_bool_str`: a declared
  flag never through `cap_flag` or `cap_param`, `cap_flag` only as a presence
  probe beside a `cap_param` read, `cap_bool_str` only in a plain assignment
  and never tested for emptiness, `cap_bool` never inside a substitution
  (`TestCapabilityScriptsReadBooleansWithCapBool`); a refused `cap_bool_str`
  names the flag and value on stderr, and `--params-stdin=false` reads no
  stdin (`TestCapBoolStrRefusalNamesTheValue`, `TestCapParamsStdinIsABoolean`);
- a Makefile recipe forwards a boolean variable's value to a script, never a
  bare flag (`scripts/make`, `TestRecipesForwardBooleanValues`).

New capability scripts are picked up automatically. A script that is *not* a
capability backend (a pure status reporter, a dev convenience) need not adopt
the contract, but anything an `action` resolves to MUST.

## Migrating an existing script

1. `source scripts/lib/capability.sh`; add `cap_init` + `cap_spec_param`s.
2. Route every human `echo`/`info` to **stderr** (use `cap_info`/`cap_warn`/`cap_error`).
3. Replace the final human "done" output with `cap_result_set*` + `cap_ok`.
4. Replace any `read -p` confirmation with a `--confirm=<phrase>` param + `cap_confirm_or_die`.
5. Remove environment **decisions** (e.g. `case $ENV in staging|prod)` that
   *chooses behavior*) — accept the already-decided inputs as params. Mechanical
   idempotency branches stay.
6. Add the `--help` / `--print-spec` handling via `cap_handle_meta`.

## Scope note (engine cluster)

The north-star bundle drives the **engine mesh only** (identity, agent,
planner, workbench, utcp — no `bff`, no product SPA).
The local engine path (`scripts/k3d/*`) is the reference implementation of this
contract. Staging/prod Azure/ArgoCD scripts (`scripts/deploy/*`) converge here
via the Makefile/ArgoCD refactor track; this contract governs them as they are
adopted as capability backends, and their interactive confirmations are
removed now (rule 3) regardless.
