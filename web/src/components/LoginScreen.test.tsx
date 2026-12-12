import { useState } from 'react'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { AuthStatus } from '../api/types'
import { LoginScreen } from './LoginScreen'

const webauthn = vi.hoisted(() => ({ supported: true }))

vi.mock('../lib/webauthn', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../lib/webauthn')>()
  return { ...actual, isPasskeySupported: () => webauthn.supported }
})

const passkeyAuth: AuthStatus = {
  auth_enabled: true,
  authenticated: false,
  passkeys_enabled: true,
  passkey_count: 1,
}

beforeEach(() => {
  webauthn.supported = true
})

describe('LoginScreen', () => {
  it('keeps the legacy password form when mounted like App does', () => {
    render(<LoginScreen onLogin={vi.fn(async () => true)} />)

    expect(screen.getByLabelText('Password')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Sign in' })).toBeInTheDocument()
    expect(
      screen.queryByRole('button', { name: 'Sign in with Passkey' }),
    ).toBeNull()
  })

  it('hides the passkey button when passkeys are unsupported', () => {
    webauthn.supported = false
    render(
      <LoginScreen
        auth={passkeyAuth}
        onLogin={vi.fn(async () => true)}
        onPasskeyLogin={vi.fn(async () => {})}
      />,
    )

    expect(
      screen.queryByRole('button', { name: 'Sign in with Passkey' }),
    ).toBeNull()
  })

  it('hides the passkey button when no passkeys are enrolled', () => {
    render(
      <LoginScreen
        auth={{ ...passkeyAuth, passkey_count: 0 }}
        onLogin={vi.fn(async () => true)}
        onPasskeyLogin={vi.fn(async () => {})}
      />,
    )

    expect(
      screen.queryByRole('button', { name: 'Sign in with Passkey' }),
    ).toBeNull()
  })

  it('shows the passkey button above the password divider when enrolled', () => {
    render(
      <LoginScreen
        auth={passkeyAuth}
        onLogin={vi.fn(async () => true)}
        onPasskeyLogin={vi.fn(async () => {})}
      />,
    )

    expect(
      screen.getByRole('button', { name: 'Sign in with Passkey' }),
    ).toBeInTheDocument()
    expect(screen.getByText('or use your password')).toBeInTheDocument()
    expect(screen.getByLabelText('Password')).toBeInTheDocument()
  })

  it('signs in with the password and reports failures', async () => {
    const onLogin = vi.fn(async () => false)
    render(<LoginScreen onLogin={onLogin} />)
    const user = userEvent.setup()

    await user.type(screen.getByLabelText('Password'), 'hunter22')
    await user.click(screen.getByRole('button', { name: 'Sign in' }))

    expect(onLogin).toHaveBeenCalledWith('hunter22')
    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Incorrect password.',
    )
  })

  it('shows the error prop in an alert', () => {
    render(
      <LoginScreen onLogin={vi.fn(async () => true)} error="Session expired." />,
    )

    expect(screen.getByRole('alert')).toHaveTextContent('Session expired.')
  })

  it('shows a server error instead of Incorrect password when login fails for another reason', async () => {
    function Harness() {
      const [error, setError] = useState<string | null>(null)
      return (
        <LoginScreen
          error={error}
          onLogin={async () => {
            setError('Too many sign-in attempts. Try again in 60 seconds.')
            return false
          }}
        />
      )
    }
    render(<Harness />)
    const user = userEvent.setup()

    await user.type(screen.getByLabelText('Password'), 'hunter22')
    await user.click(screen.getByRole('button', { name: 'Sign in' }))

    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Too many sign-in attempts. Try again in 60 seconds.',
    )
    expect(screen.queryByText('Incorrect password.')).toBeNull()
  })

  it('signs in with a passkey, disabling the password form while pending', async () => {
    let reject!: (error: unknown) => void
    const onPasskeyLogin = vi.fn(
      () =>
        new Promise<void>((_resolve, fail) => {
          reject = fail
        }),
    )
    const onLogin = vi.fn(async () => true)
    render(
      <LoginScreen
        auth={passkeyAuth}
        onLogin={onLogin}
        onPasskeyLogin={onPasskeyLogin}
      />,
    )
    const user = userEvent.setup()

    await user.click(
      screen.getByRole('button', { name: 'Sign in with Passkey' }),
    )

    expect(
      screen.getByRole('button', { name: 'Signing in...' }),
    ).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Sign in' })).toBeDisabled()

    reject(new Error('Passkey sign-in was cancelled.'))

    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Passkey sign-in was cancelled.',
    )
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'Sign in with Passkey' }),
      ).toBeEnabled(),
    )
    expect(screen.getByRole('button', { name: 'Sign in' })).toBeEnabled()
  })
})

describe('LoginScreen OIDC', () => {
  const oidcAuth: AuthStatus = {
    auth_enabled: true,
    authenticated: false,
    oidc_enabled: true,
    oidc_provider_name: 'Kanidm',
    passkeys_enabled: true,
    passkey_count: 1,
  }

  it('offers the provider link alongside password and passkey sign-in', () => {
    render(<LoginScreen auth={oidcAuth} onLogin={vi.fn(async () => true)} onPasskeyLogin={vi.fn(async () => {})} />)

    const link = screen.getByRole('link', { name: 'Sign in with Kanidm' })
    expect(link).toHaveAttribute('href', '/api/auth/oidc/login')
    expect(screen.getByLabelText('Password')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Sign in with Passkey' })).toBeInTheDocument()
  })

  it('shows only the provider link when OIDC is the only sign-in', () => {
    render(<LoginScreen auth={{ ...oidcAuth, oidc_only: true }} onLogin={vi.fn(async () => true)} onPasskeyLogin={vi.fn(async () => {})} />)

    expect(screen.getByRole('link', { name: 'Sign in with Kanidm' })).toBeInTheDocument()
    expect(screen.queryByLabelText('Password')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Sign in with Passkey' })).toBeNull()
  })

  it('falls back to a generic label without a provider name', () => {
    render(<LoginScreen auth={{ ...oidcAuth, oidc_provider_name: undefined }} onLogin={vi.fn(async () => true)} />)
    expect(screen.getByRole('link', { name: 'Sign in with SSO' })).toBeInTheDocument()
  })
})
