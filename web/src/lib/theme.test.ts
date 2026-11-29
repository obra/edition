import { afterEach, describe, expect, it } from 'vitest'
import {
  THEME_COLORS,
  THEME_STORAGE_KEY,
  applyTheme,
  createThemeStore,
  nextThemePreference,
  readThemePreference,
  resolveTheme,
  writeThemePreference,
} from './theme'
import type { ThemeEnvironment } from './theme'

interface NodeFsLike {
  readFileSync(path: string, encoding: 'utf8'): string
}

interface NodeProcessLike {
  cwd(): string
  getBuiltinModule?(id: string): NodeFsLike | undefined
}

function memoryStorage(initial: Record<string, string> = {}) {
  const data = new Map(Object.entries(initial))
  return {
    data,
    getItem: (key: string) => data.get(key) ?? null,
    setItem: (key: string, value: string) => {
      data.set(key, value)
    },
  }
}

const throwingStorage = {
  getItem: (): string | null => {
    throw new Error('SecurityError')
  },
  setItem: (): void => {
    throw new Error('QuotaExceededError')
  },
}

/** Minimal MediaQueryList whose `matches` can be flipped like an OS setting. */
function fakeMediaQuery(initial: boolean) {
  const listeners = new Set<() => void>()
  const query = {
    matches: initial,
    addEventListener: (_type: string, listener: () => void) => {
      listeners.add(listener)
    },
    set(next: boolean) {
      query.matches = next
      for (const listener of listeners) listener()
    },
  }
  return query
}

function fakeWindow() {
  const listeners = new Set<(event: StorageEvent) => void>()
  return {
    addEventListener: (_type: string, listener: (event: StorageEvent) => void) => {
      listeners.add(listener)
    },
    emit(key: string, newValue: string | null) {
      for (const listener of listeners) listener({ key, newValue } as StorageEvent)
    },
  }
}

function env(overrides: Partial<ThemeEnvironment> = {}): ThemeEnvironment {
  return {
    storage: memoryStorage(),
    mediaQuery: null,
    document,
    eventTarget: null,
    ...overrides,
  }
}

function addThemeMeta(): HTMLMetaElement {
  const meta = document.createElement('meta')
  meta.name = 'theme-color'
  meta.content = '#ffffff'
  document.head.appendChild(meta)
  return meta
}

afterEach(() => {
  document.head.querySelectorAll('meta[name="theme-color"]').forEach((m) => m.remove())
  delete document.documentElement.dataset.theme
  document.documentElement.style.colorScheme = ''
})

describe('theme preference helpers', () => {
  it('resolves system against the OS setting and passes explicit choices through', () => {
    expect(resolveTheme('system', false)).toBe('light')
    expect(resolveTheme('system', true)).toBe('dark')
    expect(resolveTheme('light', true)).toBe('light')
    expect(resolveTheme('dark', false)).toBe('dark')
  })

  it('cycles system -> light -> dark -> system', () => {
    expect(nextThemePreference('system')).toBe('light')
    expect(nextThemePreference('light')).toBe('dark')
    expect(nextThemePreference('dark')).toBe('system')
  })

  it('defaults to system for missing, unknown, or unreadable storage', () => {
    expect(readThemePreference(null)).toBe('system')
    expect(readThemePreference(memoryStorage())).toBe('system')
    expect(readThemePreference(memoryStorage({ [THEME_STORAGE_KEY]: 'sepia' }))).toBe(
      'system',
    )
    expect(readThemePreference(throwingStorage)).toBe('system')
    expect(readThemePreference(memoryStorage({ [THEME_STORAGE_KEY]: 'dark' }))).toBe('dark')
  })

  it('swallows storage write failures', () => {
    expect(() => writeThemePreference(throwingStorage, 'dark')).not.toThrow()
    const storage = memoryStorage()
    writeThemePreference(storage, 'light')
    expect(storage.data.get(THEME_STORAGE_KEY)).toBe('light')
  })

  it('applies data-theme, color-scheme, and the theme-color meta', () => {
    const meta = addThemeMeta()
    applyTheme('dark', document)
    expect(document.documentElement.dataset.theme).toBe('dark')
    expect(document.documentElement.style.colorScheme).toBe('dark')
    expect(meta.content).toBe(THEME_COLORS.dark)

    applyTheme('light', document)
    expect(document.documentElement.dataset.theme).toBe('light')
    expect(meta.content).toBe(THEME_COLORS.light)
  })
})

describe('createThemeStore', () => {
  it('applies the stored theme on creation', () => {
    createThemeStore(env({ storage: memoryStorage({ [THEME_STORAGE_KEY]: 'dark' }) }))
    expect(document.documentElement.dataset.theme).toBe('dark')
  })

  it('works without matchMedia (falls back to light for system)', () => {
    const store = createThemeStore(env({ mediaQuery: null }))
    expect(store.getSnapshot()).toEqual({ preference: 'system', resolved: 'light' })
  })

  it('persists and applies a new preference, notifying subscribers', () => {
    const storage = memoryStorage()
    const store = createThemeStore(env({ storage }))
    let notified = 0
    store.subscribe(() => {
      notified += 1
    })

    store.setPreference('dark')

    expect(store.getSnapshot()).toEqual({ preference: 'dark', resolved: 'dark' })
    expect(storage.data.get(THEME_STORAGE_KEY)).toBe('dark')
    expect(document.documentElement.dataset.theme).toBe('dark')
    expect(notified).toBe(1)
  })

  it('keeps a stable snapshot when nothing changed', () => {
    const store = createThemeStore(env())
    const before = store.getSnapshot()
    store.setPreference('system')
    expect(store.getSnapshot()).toBe(before)
  })

  it('follows OS changes only while on system', () => {
    const media = fakeMediaQuery(false)
    const store = createThemeStore(
      env({ mediaQuery: media as unknown as MediaQueryList }),
    )
    expect(store.getSnapshot().resolved).toBe('light')

    media.set(true)
    expect(store.getSnapshot()).toEqual({ preference: 'system', resolved: 'dark' })
    expect(document.documentElement.dataset.theme).toBe('dark')

    store.setPreference('light')
    media.set(false)
    media.set(true)
    expect(store.getSnapshot()).toEqual({ preference: 'light', resolved: 'light' })
    expect(document.documentElement.dataset.theme).toBe('light')
  })

  it('cyclePreference advances and returns the new preference', () => {
    const store = createThemeStore(env())
    expect(store.cyclePreference()).toBe('light')
    expect(store.cyclePreference()).toBe('dark')
    expect(store.cyclePreference()).toBe('system')
  })

  it('picks up a change made in another tab', () => {
    const win = fakeWindow()
    const store = createThemeStore(env({ eventTarget: win }))

    win.emit(THEME_STORAGE_KEY, 'dark')
    expect(store.getSnapshot().preference).toBe('dark')

    win.emit('unrelated-key', 'light')
    expect(store.getSnapshot().preference).toBe('dark')

    win.emit(THEME_STORAGE_KEY, null)
    expect(store.getSnapshot().preference).toBe('system')
  })
})

describe('index.html anti-flash script', () => {
  const nodeProcess = (globalThis as { process?: NodeProcessLike }).process
  const fs = nodeProcess?.getBuiltinModule?.('node:fs')
  const indexHtml =
    fs && nodeProcess ? fs.readFileSync(`${nodeProcess.cwd()}/index.html`, 'utf8') : ''

  it('reads the same storage key and paints the same colours as the theme store', () => {
    expect(indexHtml).toContain(`localStorage.getItem('${THEME_STORAGE_KEY}')`)
    expect(indexHtml).toContain(`'${THEME_COLORS.dark}'`)
    expect(indexHtml).toContain(`'${THEME_COLORS.light}'`)
    expect(indexHtml).toContain('(prefers-color-scheme: dark)')
    expect(indexHtml).toContain('root.style.colorScheme = theme')
  })

  it('keeps the dark canvas token and the meta colour in step', () => {
    const stylesCss =
      fs && nodeProcess
        ? fs.readFileSync(`${nodeProcess.cwd()}/src/styles.css`, 'utf8')
        : ''
    const darkBlock = stylesCss.slice(stylesCss.indexOf('[data-theme="dark"] {'))
    expect(darkBlock).toContain(`--color-canvas: ${THEME_COLORS.dark};`)
  })
})
