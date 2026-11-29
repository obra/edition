import { useId } from 'react'
import type { JSX } from 'react'
import {
  THEME_LABELS,
  THEME_PREFERENCES,
  themeStore,
  useTheme,
} from '../lib/theme'
import type { ThemePreference, ThemeStore } from '../lib/theme'
import { IconMonitor, IconMoon, IconSun } from './Icons'

const ICONS: Record<ThemePreference, (props: { className?: string }) => JSX.Element> = {
  system: IconMonitor,
  light: IconSun,
  dark: IconMoon,
}

export interface ThemeToggleProps {
  /** Injectable for tests; defaults to the app-wide store. */
  store?: ThemeStore
}

/** Compact System / Light / Dark picker for the sidebar footer. */
export function ThemeToggle({ store = themeStore }: ThemeToggleProps): JSX.Element {
  const { preference } = useTheme(store)
  const labelId = useId()

  return (
    <div
      data-testid="theme-toggle"
      className="flex items-center justify-between gap-2 px-1 text-[12px] text-muted"
    >
      <span id={labelId}>Theme</span>
      <div
        role="group"
        aria-labelledby={labelId}
        title="Shift+D cycles the theme"
        className="flex items-center rounded-lg bg-surface p-0.5 ring-1 ring-inset ring-border/80"
      >
        {THEME_PREFERENCES.map((option) => {
          const Icon = ICONS[option]
          const active = option === preference
          return (
            <button
              key={option}
              type="button"
              aria-pressed={active}
              aria-label={`${THEME_LABELS[option]} theme`}
              title={THEME_LABELS[option]}
              onClick={() => store.setPreference(option)}
              className={`flex h-6 w-7 items-center justify-center rounded-[6px] transition-colors duration-150 focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-cobalt ${
                active
                  ? 'bg-canvas text-ink shadow-[0_1px_2px_rgba(17,19,24,0.08)] dark:bg-raised'
                  : 'text-subtle hover:text-ink'
              }`}
            >
              <Icon className="h-3.5 w-3.5" />
            </button>
          )
        })}
      </div>
    </div>
  )
}
