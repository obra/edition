import { useState } from 'react'
import type { FormEvent } from 'react'
import type { AuthStatus } from '../api/types'
import { isPasskeySupported } from '../lib/webauthn'

export interface LoginScreenProps {
  auth?: AuthStatus
  onLogin: (password: string, username?: string) => Promise<boolean>
  onPasskeyLogin?: (username?: string) => Promise<void>
  error?: string | null
}

const primaryClass = 'min-h-[44px] w-full rounded-lg bg-cobalt-fill px-3 text-sm font-medium text-white transition-colors duration-150 hover:bg-cobalt-fill-hover disabled:cursor-not-allowed disabled:opacity-60 sm:min-h-[38px]'
const inputClass = 'mt-1.5 min-h-[44px] w-full rounded-lg border border-border bg-canvas px-3 text-sm text-ink placeholder:text-subtle focus:border-cobalt focus:outline-none focus:ring-1 focus:ring-cobalt sm:min-h-[38px]'

/** Path that starts the server-side OIDC redirect flow. */
export const OIDC_LOGIN_PATH = '/api/auth/oidc/login'

const secondaryClass = 'min-h-[44px] w-full rounded-lg border border-border bg-canvas px-3 text-sm font-medium text-ink transition-colors duration-150 hover:border-cobalt disabled:cursor-not-allowed disabled:opacity-60 sm:min-h-[38px]'

export function LoginScreen({ auth, onLogin, onPasskeyLogin, error }: LoginScreenProps) {
  const [password, setPassword] = useState('')
  const [pending, setPending] = useState(false)
  const [passPending, setPassPending] = useState(false)
  const [message, setMessage] = useState<string | null>(null)
  const [invalidCredentials, setInvalidCredentials] = useState(false)
  const busy = pending || passPending
  const showOIDC = Boolean(auth?.oidc_enabled)
  const oidcOnly = showOIDC && Boolean(auth?.oidc_only)
  const oidcLabel = `Sign in with ${auth?.oidc_provider_name || 'SSO'}`
  const showPasskey = !oidcOnly && Boolean(onPasskeyLogin) && isPasskeySupported() &&
    Boolean(auth?.passkeys_enabled) && (auth?.passkey_count ?? 0) > 0
  const alert = (message && message.length > 0 ? message : null) ??
    (error && error.length > 0 ? error : null) ??
    (invalidCredentials ? 'Incorrect password.' : null)

  async function handleSubmit(event: FormEvent<HTMLFormElement>): Promise<void> {
    event.preventDefault()
    if (busy) return
    setPending(true)
    setMessage(null)
    setInvalidCredentials(false)
    const accepted = await onLogin(password)
    setPending(false)
    if (!accepted) setInvalidCredentials(true)
  }

  async function handlePasskey(): Promise<void> {
    if (!onPasskeyLogin || busy) return
    setPassPending(true)
    setMessage(null)
    try {
      await onPasskeyLogin()
    } catch (err) {
      setMessage(err instanceof Error ? err.message : 'Passkey sign-in failed.')
    } finally {
      setPassPending(false)
    }
  }

  return (
    <div className="edition-app-shell flex items-center justify-center bg-canvas safe-px-4 pt-[var(--safe-top)] pb-[var(--safe-bottom)] text-ink">
      <div className="w-full max-w-sm">
        <h1 className="font-serif text-[32px] font-semibold leading-none tracking-[-0.03em] text-ink">Edition</h1>
        <p className="mt-2 text-sm text-muted">Sign in to your reader.</p>

        {showOIDC ? (
          <>
            <a href={OIDC_LOGIN_PATH} className={`mt-8 flex items-center justify-center ${oidcOnly ? primaryClass : secondaryClass}`}>
              {oidcLabel}
            </a>
            {oidcOnly && alert ? <p role="alert" className="mt-3 text-[13px] text-crimson">{alert}</p> : null}
            {!oidcOnly ? (
              <div className="my-5 flex items-center gap-3 text-[12px] text-subtle">
                <span className="h-px flex-1 bg-border" />
                or
                <span className="h-px flex-1 bg-border" />
              </div>
            ) : null}
          </>
        ) : null}

        {showPasskey ? (
          <>
            <button type="button" disabled={busy} onClick={() => void handlePasskey()} className={`${showOIDC ? '' : 'mt-8 '}${primaryClass}`}>
              {passPending ? 'Signing in...' : 'Sign in with Passkey'}
            </button>
            <div className="my-5 flex items-center gap-3 text-[12px] text-subtle">
              <span className="h-px flex-1 bg-border" />
              or use your password
              <span className="h-px flex-1 bg-border" />
            </div>
          </>
        ) : null}

        {oidcOnly ? null : <form noValidate onSubmit={handleSubmit} className={showPasskey || showOIDC ? '' : 'mt-8'}>
          <label htmlFor="login-password" className="block text-[13px] font-medium text-prose">Password</label>
          <input id="login-password" type="password" aria-label="Password" autoComplete="current-password" value={password}
            className={inputClass} onChange={(event) => { setPassword(event.target.value); setMessage(null); setInvalidCredentials(false) }} />
          {alert ? <p role="alert" className="mt-3 text-[13px] text-crimson">{alert}</p> : null}
          <button type="submit" disabled={busy} className={`mt-5 ${primaryClass}`}>Sign in</button>
        </form>}
      </div>
    </div>
  )
}
