import { accessSync, constants, statSync } from 'node:fs'
import { resolve } from 'node:path'
import { chromium } from 'playwright-core'

export const launchTimeout = 8_000

export function executableChromiumPaths(candidates: string[]): string[] {
  return [...new Set(candidates.filter(Boolean).map((path) => resolve(path)))].filter((path) => {
    try {
      accessSync(path, constants.X_OK)
      return statSync(path).isFile()
    } catch {
      return false
    }
  })
}

export async function launchFirstChromium(paths: string[]) {
  const failures: unknown[] = []
  for (const executablePath of paths) {
    try {
      const browser = await chromium.launch({ executablePath, headless: true, timeout: launchTimeout })
      return { browser, executablePath }
    } catch (error) {
      failures.push(error)
    }
  }
  throw new AggregateError(failures, 'No local Chromium could start. Set CHROMIUM_PATH to a launchable browser executable.')
}
