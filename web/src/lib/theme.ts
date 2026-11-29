import { useSyncExternalStore } from 'react'

/** What the reader picked. `system` follows the OS `prefers-color-scheme`. */
export type ThemePreference = 'system' | 'light' | 'dark'
/** What is actually painted, written to `<html data-theme>`. */
export type ResolvedTheme = 'light' | 'dark'

export const THEME_PREFERENCES: readonly ThemePreference[] = ['system', 'light', 'dark']

/**
 * Keep in sync with the anti-flash inline script in index.html, which applies
 * the stored theme before the bundle loads (theme.test.ts pins both).
 */
export const THEME_STORAGE_KEY = 'edition-theme'

/** Browser chrome colour (`<meta name="theme-color">`); matches `--color-canvas`. */
export const THEME_COLORS: Record<ResolvedTheme, string> = {
  light: '#ffffff',
  dark: '#121418',
}

const DARK_QUERY = '(prefers-color-scheme: dark)'

export function isThemePreference(value: unknown): value is ThemePreference {
  return value === 'system' || value === 'light' || value === 'dark'
}

export function resolveTheme(
  preference: ThemePreference,
  systemPrefersDark: boolean,
): ResolvedTheme {
  if (preference === 'system') return systemPrefersDark ? 'dark' : 'light'
  return preference
}

/** System -> Light -> Dark -> System, used by the keyboard shortcut. */
export function nextThemePreference(preference: ThemePreference): ThemePreference {
  const index = THEME_PREFERENCES.indexOf(preference)
  return THEME_PREFERENCES[(index + 1) % THEME_PREFERENCES.length]
}

type StorageLike = Pick<Storage, 'getItem' | 'setItem'>

export function readThemePreference(storage: StorageLike | null): ThemePreference {
  try {
    const stored = storage?.getItem(THEME_STORAGE_KEY)
    return isThemePreference(stored) ? stored : 'system'
  } catch {
    // Storage can throw (Safari private mode, blocked site data).
    return 'system'
  }
}

export function writeThemePreference(
  storage: StorageLike | null,
  preference: ThemePreference,
): void {
  try {
    storage?.setItem(THEME_STORAGE_KEY, preference)
  } catch {
    // Best-effort: the choice still applies for this session.
  }
}

export function applyTheme(theme: ResolvedTheme, doc: Document): void {
  const root = doc.documentElement
  root.dataset.theme = theme
  root.style.colorScheme = theme
  doc
    .querySelector('meta[name="theme-color"]')
    ?.setAttribute('content', THEME_COLORS[theme])
}

export interface ThemeState {
  preference: ThemePreference
  resolved: ResolvedTheme
}

export interface ThemeStore {
  getSnapshot: () => ThemeState
  subscribe: (listener: () => void) => () => void
  setPreference: (preference: ThemePreference) => void
  /** Advances to the next preference and returns it. */
  cyclePreference: () => ThemePreference
}

export interface ThemeEnvironment {
  storage: StorageLike | null
  /** null when the platform has no matchMedia (e.g. jsdom). */
  mediaQuery: MediaQueryList | null
  document: Document | null
  /** Window to listen on for cross-tab `storage` events. */
  eventTarget: {
    addEventListener(type: 'storage', listener: (event: StorageEvent) => void): void
  } | null
}

export function createThemeStore(env: ThemeEnvironment): ThemeStore {
  const listeners = new Set<() => void>()
  const systemDark = () => env.mediaQuery?.matches ?? false

  const compute = (preference: ThemePreference): ThemeState => ({
    preference,
    resolved: resolveTheme(preference, systemDark()),
  })

  let state = compute(readThemePreference(env.storage))

  const commit = (next: ThemeState) => {
    if (env.document) applyTheme(next.resolved, env.document)
    if (next.preference === state.preference && next.resolved === state.resolved) {
      return
    }
    state = next
    for (const listener of listeners) listener()
  }

  // Apply once at startup too: the inline script in index.html is only the
  // anti-flash fast path (an old cached shell may not have it).
  if (env.document) applyTheme(state.resolved, env.document)

  env.mediaQuery?.addEventListener?.('change', () => {
    commit(compute(state.preference))
  })

  env.eventTarget?.addEventListener('storage', (event: StorageEvent) => {
    if (event.key !== THEME_STORAGE_KEY) return
    commit(compute(isThemePreference(event.newValue) ? event.newValue : 'system'))
  })

  const setPreference = (preference: ThemePreference) => {
    writeThemePreference(env.storage, preference)
    commit(compute(preference))
  }

  return {
    getSnapshot: () => state,
    subscribe: (listener) => {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
    setPreference,
    cyclePreference: () => {
      const next = nextThemePreference(state.preference)
      setPreference(next)
      return next
    },
  }
}

function browserEnvironment(): ThemeEnvironment {
  if (typeof window === 'undefined') {
    return { storage: null, mediaQuery: null, document: null, eventTarget: null }
  }
  let storage: StorageLike | null = null
  try {
    storage = window.localStorage
  } catch {
    storage = null
  }
  return {
    storage,
    mediaQuery:
      typeof window.matchMedia === 'function' ? window.matchMedia(DARK_QUERY) : null,
    document: window.document,
    eventTarget: window,
  }
}

export const themeStore: ThemeStore = createThemeStore(browserEnvironment())

export function useTheme(store: ThemeStore = themeStore): ThemeState {
  return useSyncExternalStore(store.subscribe, store.getSnapshot, store.getSnapshot)
}

export const THEME_LABELS: Record<ThemePreference, string> = {
  system: 'System',
  light: 'Light',
  dark: 'Dark',
}
