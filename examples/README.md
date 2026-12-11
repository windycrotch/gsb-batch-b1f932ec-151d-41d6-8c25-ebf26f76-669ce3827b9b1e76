# Examples: verifying entry reachability and the memory budget

Two reproducible local samples for the `unused-exports` rule's entry
reachability and the run's memory budget. Build the binary first:

```sh
go build -o /tmp/slop-police ./cmd/slop-police   # slop-police.exe on Windows
```

## entry-reachability/

A small project with `"entry": ["src/main.ts"]`. Run it with:

```sh
cd examples/entry-reachability
/tmp/slop-police            # or: path\to\slop-police.exe
```

The expected output is in [entry-reachability/expected.txt](entry-reachability/expected.txt)
(the run exits 1, since the findings are errors). What it demonstrates:

- Only files reachable from the entry (`src/main.ts`), the test
  (`src/live.test.ts`) and the component (`components/page.astro`) along
  import chains are alive:
  - `src/dead.ts` and `src/helper.ts` (imported only by `dead.ts`) are
    reported as `File is never imported from an entry point`.
  - `src/live.ts`'s `usedByDeadCode` is imported only by the dead file, and
    a dead file's uses don't count: `Export usedByDeadCode is never used`.
  - `src/fixture.ts` is imported only by the test, so it is alive and its
    used export is not reported.
  - `components/page.astro` imports `src/component-used.ts`, so that file is
    alive and `renderWidget` counts as used; its other export is reported.
- Declaration files (`types/flags.d.ts`) and module augmentation files
  (`src/global.ts`) take effect without being imported: unreachable, but not
  reported.
- A dynamic import (`src/lazy.ts`) and an import type without a member
  (`src/whole-module.ts`, via `typeof import(...)`) use the whole module.
- The entry's `export * from "./exposed/index.ts"` exposes the whole chain
  (`exposed/index.ts` → `exposed/mid.ts` → `exposed/leaf.ts`), so nothing in
  it is reported.
- `// slop-police-ignore unused-exports` on `src/live.ts`'s `debug` export
  suppresses its finding (and `unused-ignore` doesn't complain, since the
  comment does suppress one).

Run it without the entry option to compare (all files count as alive then,
so the two `File is never imported` findings go away and the dead file's
uses count): delete the `"entry"` line from `slop-police.json` and run again.

## Scale, memory and determinism: scripts/verify-scale.mjs

From the repository root:

```sh
node scripts/verify-scale.mjs --binary /tmp/slop-police --runs 10 --budget-gb 0.5
```

It generates a 240-file, 6-project repository in a temp directory and checks:

1. every run's stdout is byte-identical to the first run's;
2. the P95 wall time of a run is at most 8 s;
3. with `SLOP_POLICE_MEMORY_GB=0.5`, the peak heap the binary prints with
   `SLOP_POLICE_TIMING=1` stays within 1.5x the budget (over the budget, the
   run releases the checkers of the projects outside the current batch and
   collects them).

`--keep` keeps the generated repository for inspection.
