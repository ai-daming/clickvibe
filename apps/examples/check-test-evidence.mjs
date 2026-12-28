// ClickVibe project example: one Go protocol shard and one Web settings suite.
import { spawnSync } from 'node:child_process'
import { readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

const {
  CV_CHECK_BASELINE: baseline, CV_CHECK_CANDIDATE: candidate, CV_CHECK_RUN_ID: runID,
  CV_CHECK_PLAN_PATH: planPath, CV_CHECK_RESULTS_PATH: resultsPath,
  CV_CHECK_ARTIFACT_DIR: artifactDir,
} = process.env

const demoItems = [
  { id: 'go/protocol/0-of-16', reason: '检查协议分片' },
  { id: 'web/project-rules', reason: '项目规则及测试证据接入指南' },
]
if (!baseline || !candidate || !runID || !planPath) {
  throw new Error('Requires the project-check baseline, candidate, run ID and plan path')
}

if (process.argv[2] === 'plan') {
  const patch = spawnSync('git', ['diff', '--no-renames', '--name-only', '-z', baseline, candidate], { encoding: 'utf8' })
  if (patch.status !== 0) throw new Error(patch.stderr || 'Unable to compare the baseline and candidate')
  const paths = patch.stdout.split('\0').filter(Boolean)
  const docsOnly = paths.length > 0 && paths.every((p) =>
    p === 'README.md' || (p.startsWith('docs/') && p !== 'docs/issue-contract.md'),
  )
  writeJSON(planPath, {
    run_id: runID,
    reason: docsOnly ? '候选仅修改仓库文档' : '演示项目的两项定向检查',
    items: docsOnly ? [] : demoItems,
  })
} else if (process.argv[2] === 'run' && resultsPath && artifactDir) {
  const plan = JSON.parse(readFileSync(planPath, 'utf8'))
  if (plan.run_id !== runID) throw new Error('Plan belongs to a different check run')
  const items = plan.items.map(({ id }) => {
    console.log(`Running ${id}`)
    const result = id === demoItems[0].id ? runGoShard() : runWebSuite()
    return { id, ...result }
  })
  writeJSON(resultsPath, { run_id: runID, items })
  process.exitCode = items.every(({ status }) => status === 'passed') ? 0 : 1
} else {
  throw new Error('Expected plan or run with the corresponding project-check paths')
}

function writeJSON(path, value) {
  writeFileSync(path, `${JSON.stringify(value, null, 2)}\n`)
}

function runGoShard() {
  const source = 'go-shard.log'
  const result = spawnSync('bash', ['../scripts/go-test-shard.sh', '0', '16', './internal/protocol', '-json', '-count=1'], {
    cwd: 'apps', encoding: 'utf8', maxBuffer: 4 << 20,
  })
  writeFileSync(join(artifactDir, source), [result.stdout, result.stderr, result.error?.message].filter(Boolean).join('\n'))
  if (result.status !== 0) return { source, status: 'failed' }
  const selected = Number(result.stdout.match(/^Running shard \d+\/\d+ of \S+: (\d+)\//m)?.[1] ?? 0)
  const passed = result.stdout.split('\n').filter((line) => line.startsWith('{')).map(JSON.parse)
    .filter((event) => event.Action === 'pass' && event.Test && !event.Test.includes('/')).length
  return { source, status: selected > 0 && passed === selected ? 'passed' : 'skipped' }
}

function runWebSuite() {
  const source = 'web-project-rules.json'
  const output = join(artifactDir, source)
  const install = spawnSync('npm', ['ci', '--no-audit', '--no-fund', '--prefer-offline', '--fetch-retries=0'], { cwd: 'apps/web', stdio: 'inherit' })
  if (install.status !== 0) return { source: 'stderr', status: 'failed' }
  const result = spawnSync('npm', ['test', '--', 'src/projectRules.test.tsx', '--reporter=json', `--outputFile=${output}`], {
    cwd: 'apps/web', stdio: 'inherit',
  })
  if (result.status !== 0) return { source, status: 'failed' }
  const report = JSON.parse(readFileSync(output, 'utf8'))
  const passed = report.success && report.numTotalTests > 0 && report.numPassedTests === report.numTotalTests
  return { source, status: passed ? 'passed' : 'skipped' }
}
