import type { Theme } from '@evernet/shared-ts'

export const preferenceKey = 'evernet.desktop.preferences.v1'
export const themeKey = 'evernet.theme'

export function readTheme(): Theme {
  try {
    const value: unknown = localStorage.getItem(themeKey) ?? JSON.parse(localStorage.getItem(preferenceKey) ?? '{}')?.theme
    if (value === 'dark' || value === 'light') return value
  } catch { /* Storage may be disabled during startup. */ }
  return 'system'
}

export function systemTheme(): 'dark' | 'light' {
  return window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light'
}

export function applyTheme(theme: Theme, systemDark: boolean) {
  const effective = theme === 'system' ? (systemDark ? 'dark' : 'light') : theme
  document.documentElement.dataset.theme = effective
  document.documentElement.style.colorScheme = effective
}
