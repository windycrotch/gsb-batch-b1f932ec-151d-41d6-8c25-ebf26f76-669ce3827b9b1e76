// Verifies slop-police on a generated multi-project repository:
//
//   1. repeated runs produce byte-identical output
//   2. the P95 wall time of a full run is at most 8 s
//   3. with SLOP_POLICE_MEMORY_GB set, the peak heap the binary reports stays
//      within 1.5x the budget (the run releases checker state between batches)
//
// The repository is generated in a temp directory: 6 TypeScript projects of
// 40 files each (240 files), importing each other in a fixed pattern, with
// some files nothing can reach from the entry point.
//
//   node scripts/verify-scale.mjs [--binary <path>] [--runs <n>] [--budget-gb <gb>] [--keep]
//
// With no --binary, ./slop-police[.exe] is built from the working tree first.
import { execFileSync, spawnSync } from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { parseArgs } from 'node:util'

const { values } = parseArgs({
  options: {
    binary: { type: 'string' },
    runs: { type: 'string', default: '10' },
    'budget-gb': { type: 'string', default: '0.5' },
    keep: { type: 'boolean', default: false },
  },
})
const runs = Number(values.runs)
const budgetGb = Number(values['budget-gb'])
if (!(runs > 0) || !(budgetGb > 0)) {
  console.error('runs and budget-gb must be positive numbers')
  process.exit(2)
}

const root = path.resolve(import.meta.dirname, '..')
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'slop-police-scale-'))
const repo = path.join(tmp, 'repo')
let failed = false
const check = (ok, label, detail) => {
  console.log(`${ok ? 'PASS' : 'FAIL'}  ${label}${detail ? ` (${detail})` : ''}`)
  failed ||= !ok
}

// mulberry32: deterministic content, so the findings are stable.
const rand = (seed) => () => {
  seed |= 0
  seed = (seed + 0x6d2b79f5) | 0
  let t = Math.imul(seed ^ (seed >>> 15), 1 | seed)
  t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t
  return ((t ^ (t >>> 14)) >>> 0) / 4294967296
}

const PROJECTS = 6
const FILES = 40 // per project; 240 files total
const tsconfig = JSON.stringify({
  compilerOptions: {
    strict: true,
    module: 'ESNext',
    moduleResolution: 'Bundler',
    allowImportingTsExtensions: true,
    noEmit: true,
    target: 'ES2020',
  },
  include: ['src'],
})

function generate() {
  const write = (rel, content) => {
    const file = path.join(repo, rel)
    fs.mkdirSync(path.dirname(file), { recursive: true })
    fs.writeFileSync(file, content)
  }
  const projects = []
  for (let p = 0; p < PROJECTS; p++) projects.push(`packages/p${p}/tsconfig.json`)
  write(
    'slop-police.json',
    JSON.stringify({
      projects,
      testFiles: ['**/*.test.ts'],
      entry: ['packages/p0/src/main.ts'],
    }),
  )
  for (let p = 0; p < PROJECTS; p++) {
    write(`packages/p${p}/tsconfig.json`, tsconfig)
    const next = rand(p + 1)
    for (let f = 0; f < FILES; f++) {
      const lines = []
      // Each file imports two others: one in its own project, one in the
      // next, so the projects share checker work through each other.
      const local = (f + 1) % FILES
      const remoteP = (p + 1) % PROJECTS
      const remoteF = Math.floor(next() * FILES)
      lines.push(`import { value${local} } from "./file${local}.ts";`)
      lines.push(`import { value${remoteF} } from "../../p${remoteP}/src/file${remoteF}.ts";`)
      lines.push(`export const value${f} = ${f};`)
      lines.push(`export const used${f} = value${local} + value${remoteF};`)
      lines.push(`export const spare${f} = ${f * 2};`)
      lines.push(`export const total${f} = used${f} + spare${f};`)
      write(`packages/p${p}/src/file${f}.ts`, lines.join('\n') + '\n')
    }
    // Two files per project that no entry reaches.
    write(`packages/p${p}/src/dead0.ts`, `import { value0 } from "./file0.ts";\nexport const dead = value0;\n`)
    write(`packages/p${p}/src/dead1.ts`, `export const alone = ${p};\n`)
    // A test file per project: an entry point whose uses count.
    write(
      `packages/p${p}/src/file0.test.ts`,
      `import { value0 } from "./file0.ts";\nexport const check = value0;\n`,
    )
  }
  // The entry imports file0..file4 of p0; everything else hangs off the
  // import chain.
  const imports = []
  for (let f = 0; f < 5; f++) imports.push(`import { value${f} } from "./file${f}.ts";`)
  write('packages/p0/src/main.ts', `${imports.join('\n')}\nexport const app = [${[0, 1, 2, 3, 4].map((f) => `value${f}`).join(', ')}];\n`)
}

const binary = () => {
  if (values.binary) return path.resolve(values.binary)
  const out = path.join(tmp, process.platform === 'win32' ? 'slop-police.exe' : 'slop-police')
  execFileSync('go', ['build', '-o', out, './cmd/slop-police'], { cwd: root, stdio: 'inherit' })
  return out
}

try {
  generate()
  const bin = binary()
  const env = {
    ...process.env,
    SLOP_POLICE_MEMORY_GB: String(budgetGb),
    SLOP_POLICE_TIMING: '1',
  }
  const times = []
  const peaks = []
  let expected
  for (let i = 0; i < runs; i++) {
    const start = process.hrtime.bigint()
    const result = spawnSync(bin, { cwd: repo, env, encoding: 'utf8', maxBuffer: 64 << 20 })
    const ms = Number(process.hrtime.bigint() - start) / 1e6
    if (result.error) throw result.error
    times.push(ms)
    const peak = /peak heap\s+([\d.]+)MB/.exec(result.stderr)
    if (peak) peaks.push(Number(peak[1]))
    const output = `exit ${result.status}\n${result.stdout}`
    if (expected === undefined) {
      expected = output
      const findings = (result.stdout.match(/^packages\//gm) || []).length
      console.log(`run 1: exit ${result.status}, ${findings} findings, ${ms.toFixed(0)} ms`)
    } else {
      check(output === expected, `run ${i + 1} byte-identical to run 1`)
    }
  }
  times.sort((a, b) => a - b)
  const p95 = times[Math.min(times.length - 1, Math.ceil(0.95 * times.length) - 1)]
  check(p95 <= 8000, `P95 wall time ${p95.toFixed(0)} ms <= 8000 ms`, `min ${times[0].toFixed(0)} ms, ${runs} runs`)
  if (peaks.length === runs) {
    const peak = Math.max(...peaks)
    const budget = budgetGb * 1024
    check(peak <= 1.5 * budget, `peak heap ${peak.toFixed(0)} MB <= 1.5 x ${budget.toFixed(0)} MB budget`)
  } else {
    check(false, 'peak heap reported by every run', `got ${peaks.length}/${runs}`)
  }
  console.log(failed ? '\nFAILED' : '\nOK')
  process.exitCode = failed ? 1 : 0
} finally {
  if (!values.keep) fs.rmSync(tmp, { recursive: true, force: true })
  else console.log(`kept ${tmp}`)
}
