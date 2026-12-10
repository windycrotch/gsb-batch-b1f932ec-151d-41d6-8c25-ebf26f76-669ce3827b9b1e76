# Unresolved-hint consistency, confidence-priority budgets, and lifecycle verification

This document describes the behavior added for the cross-query unresolved-hint
and token-budget task (work item 76518) and how to reproduce every acceptance
check locally.

## Contract

For a resolved target symbol, `get_callers`, `get_impact`, and
`find_references` now derive `data.unresolved_hints` from **one canonical
graph-layer selector** (`internal/graph/hints.go`,
`Graph.UnresolvedHintsFor` / `ReadView.UnresolvedHintsFor`):

- `count` is the total number of active call sites that may denote the target;
  `samples` is the first 5 matches in canonical source order
  (`file, line, column, lookup_key, caller UID`).
- The three entries return the same `count` and the same ordered sample set
  (the MCP tests assert byte-identical hint fragments).
- `CallStatusExternal` sites (stdlib / builtins / third-party / macros) are
  never counted.
- Ambiguous sites whose resolver `Candidates` contain the target UID match
  exactly.
- Lexical matches require the callee leaf name to equal the target name.
- A site whose explicit qualified identity resolves to a **different known
  symbol** (same leaf name, different qualifier) is rejected; bare calls and
  calls through unknown/dynamic receivers remain plausible hints.

Budget enforcement (`internal/mcp/formatter.go`):

- Handlers present their primary collections confidence-descending
  (`ResolutionTier` ascending). The formatter binary-searches the largest
  prefix that fits the tool token budget, so trimming keeps the highest
  confidence entries first.
- Token estimates are converged with the stamped `metadata.estimated_tokens`
  so the decision describes the returned body exactly; the returned body is
  guaranteed at or under `token_budget` whenever any render fits.
- If the zero-item envelope plus all hint samples overflows, hint *samples*
  are shrunk first while `unresolved_hints.count` stays the true total. A
  minimal valid envelope is the final safety net.
- `total >= returned` always; `confidence_summary.certain + likely +
  unresolved == returned` for every rendered response.

Concurrency and shutdown:

- All graph reads run under `Graph.mu` via `Handler`'s `View`; handlers only
  retain cloned summaries, so formatting after the read lock is released never
  observes mutated state.
- The MCP server recovers panics at the `tools/call` boundary and in the
  stdio reader goroutine, converting them to JSON-RPC internal errors instead
  of crashing. Cancelled contexts return `context.Canceled` from
  `HandleCall`; in-flight queries otherwise run to completion.

## Reproducible sample repositories

Two deterministic fixtures are provided:

1. **Exact-count graph fixture** (`internal/verify/fixture.go`,
   `BuildScaleGraph`): exactly **2000 symbols, 8000 call edges, 500
   unresolved call sites** targeting `scale::core::TargetFunc`, plus a
   240-edge mixed-confidence fan-in. Built through the public
   Node/Edge/CallSite APIs and verified with `VerifyIndexConsistency`.
   A small precision fixture adds external/builtin, wrong-qualifier,
   name-mismatch, ambiguous-candidate, and dynamic-receiver decoys; a budget
   fixture adds 120 mixed-confidence callers.
2. **On-disk Go source repository** (`verify.WriteSampleSourceRepo`, exposed
   via `ggctx-verify --write-source-repo <dir>`): 40 packages x 50 workers
   (2000 functions), a `core.TargetFunc` target with resolved callers, and
   512 dynamic/interface call sites whose leaf is `TargetFunc` (the real
   tree-sitter pipeline indexes it: 66 files / 2678 nodes / 7422 edges /
   512 call sites in the recorded run).

## Run the checks

```bash
# One command: formatting, vet, focused tests, the task toolchain probes
# (including TestBudget -count=5 -race and the full mcp suite under -race),
# the standalone harness, and a real-binary end-to-end smoke.
bash scripts/verify_task.sh

# Standalone harness (prints a human report and writes JSON):
go run ./cmd/ggctx-verify --json-out report.json
#   flags: --iterations 200 --goroutines 8 --rounds 25
#           --skip-perf --skip-shutdown --write-source-repo DIR

# Targeted Go tests:
go test ./internal/graph/ -run TestUnresolvedHints -count=1
go test ./internal/verify/ -count=1
go test ./internal/mcp/ -run 'TestTask76518|TestHandlerThreeEntriesConsistentUnresolvedHints|TestBudgetConfidencePriorityAndSelfConsistency' -count=1
go test -race ./internal/mcp/... -count=1
go test ./internal/mcp/... -run TestBudget -count=5 -race   # task probe
go test ./internal/mcp/... -run TestHandler -count=1        # task probe

# Real binary end-to-end against the generated source repo:
go build -o gographctx ./cmd/gographctx
go run ./cmd/ggctx-verify --write-source-repo ./sample-go-repo --skip-perf --skip-shutdown
./gographctx index ./sample-go-repo --force --format json
./gographctx query get_callers     --path ./sample-go-repo --symbol core::TargetFunc --format json
./gographctx query get_impact     --path ./sample-go-repo --symbol core::TargetFunc --format json
./gographctx query find_references --path ./sample-go-repo --symbol core::TargetFunc --format json
```

## Recorded results (windows/amd64, Go 1.27.4, warm cache)

- A1: all three entries report `unresolved_hints.count = 500` with identical
  fingerprints and byte-identical sample fragments on the exact fixture.
- A2: precision fixture counts exactly the 5 plausible sites; both external
  sites, the name mismatch, and the `other::Helper` wrong-qualifier decoy are
  excluded by all three entries.
- A3/A4: at a 512-token budget over 120 mixed-confidence callers, every
  retained item is the confidence-ranked prefix; `estimated_tokens <= budget`,
  `total >= returned`, and the confidence counts sum to `returned`.
- A5/A6: 200 rounds x 3 tools after warmup — per-tool P95 ~2–7 ms and P99
  ~3–14 ms (limits 25/60 ms); peak resident-set delta ~6–9 MB in the isolated
  `internal/verify` gate (worst observed harness run ~35 MB, limit 40 MB).
- A7: 8 goroutines x 25 rounds x 3 tools (600 calls) all return one hint
  fingerprint/count; `go test -race ./internal/mcp/...` is clean.
- A8: real `mcp.Server` JSON-RPC session over pipes with a cancel/close
  mid-burst plus 24 concurrent atomic `ReplaceFile` mutations: Serve returns,
  zero panics, post-shutdown queries are consistent, a pre-cancelled context
  returns `context.Canceled`, and `VerifyIndexConsistency` passes.
- End-to-end on the generated source repo with the built binary: the three
  CLI queries report the same 512 hints and the same leading samples; budget
  trimming keeps only certain (>=0.95 confidence) entries and stays within
  the 4000-token default budget.
