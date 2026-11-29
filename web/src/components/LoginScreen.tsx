import { useState } from 'react'
import type { FormEvent, JSX } from 'react'

export interface LoginScreenProps {
  onLogin: (password: string) => Promise<boolean>
  error?: string | null
}

export function LoginScreen({ onLogin, error }: LoginScreenProps): JSX.Element {
  const [password, setPassword] = useState('')
  const [pending, setPending] = useState(false)
  const [failed, setFailed] = useState(false)

  async function handleSubmit(event: FormEvent<HTMLFormElement>): Promise<void> {
    event.preventDefault()
    if (pending) return
    setPending(true)
    setFailed(false)
    const accepted = await onLogin(password)
    setPending(false)
    if (!accepted) {
      setFailed(true)
    }
  }

  const message = failed ? 'Incorrect password.' : (error ?? null)

  return (
    <div className="edition-app-shell flex items-center justify-center bg-canvas safe-px-4 pt-[var(--safe-top)] pb-[var(--safe-bottom)] text-ink">
      <form onSubmit={handleSubmit} className="w-full max-w-sm">
        <h1 className="font-serif text-[32px] font-semibold leading-none tracking-[-0.03em] text-ink">
          Edition
        </h1>
        <p className="mt-2 text-sm text-muted">Sign in to your reader.</p>

        <label
          htmlFor="login-password"
          className="mt-8 block text-[13px] font-medium text-prose"
        >
          Password
        </label>
        <input
          id="login-password"
          type="password"
          aria-label="Password"
          autoComplete="current-password"
          value={password}
          onChange={(event) => setPassword(event.target.value)}
          className="mt-1.5 w-full rounded-lg border border-border bg-canvas px-3 py-2 text-sm text-ink placeholder:text-subtle focus:border-cobalt focus:outline-none focus:ring-1 focus:ring-cobalt"
        />

        {message ? (
          <p role="alert" className="mt-3 text-[13px] text-crimson">
            {message}
          </p>
        ) : null}

        <button
          type="submit"
          disabled={pending}
          className="mt-5 w-full rounded-lg bg-cobalt-fill px-3 py-2 text-sm font-medium text-white transition-colors duration-150 hover:bg-cobalt-fill-hover disabled:cursor-not-allowed disabled:opacity-60"
        >
          Sign in
        </button>
      </form>
    </div>
  )
}

export default LoginScreen
