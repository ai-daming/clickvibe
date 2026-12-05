#!/usr/bin/env node
// Vite empties the output dir on every build, including the tracked
// `.gitkeep` that keeps `//go:embed all:dist` compilable in a fresh checkout
// (before the first console build). Restore it after each build.
import { existsSync, mkdirSync, writeFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const distDir = join(dirname(fileURLToPath(import.meta.url)), '..', '..', 'daemon', 'internal', 'webui', 'dist')
const keep = join(distDir, '.gitkeep')

mkdirSync(distDir, { recursive: true })
if (!existsSync(keep)) {
  writeFileSync(keep, '')
  console.log('restored', keep)
}
