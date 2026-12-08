import { applyTheme, readTheme, systemTheme } from './theme'

applyTheme(readTheme(), systemTheme() === 'dark')
