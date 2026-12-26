import { useCallback, useEffect, useState } from 'react'
import { authenticatedFetch, isUnauthorizedResponseError } from '../api/client'

export type AdminUser = {
  id: number
  username: string
  disabled: boolean
  role: 'viewer' | 'auditor' | 'operator' | 'admin' | string
  mfa_enabled: boolean
  created_at: string
  updated_at: string
}

const tokenStorageKey = 'mcm_admin_token'

export function useAuthSession() {
  const [token, setToken] = useState<string | null>(() =>
    typeof window !== 'undefined' ? window.localStorage.getItem(tokenStorageKey) : null,
  )
  const [currentUser, setCurrentUser] = useState<AdminUser | null>(null)
  // The stored session could not be verified for a reason other than a 401
  // (MCM restarting, a proxy error, no network): it may still be valid.
  const [restoreFailed, setRestoreFailed] = useState(false)
  const [restoreAttempt, setRestoreAttempt] = useState(0)

  const handleLogin = useCallback((newToken: string, user: AdminUser) => {
    window.localStorage.setItem(tokenStorageKey, newToken)
    setRestoreFailed(false)
    setCurrentUser(user)
    setToken(newToken)
  }, [])

  const handleLogout = useCallback(() => {
    window.localStorage.removeItem(tokenStorageKey)
    setRestoreFailed(false)
    setCurrentUser(null)
    setToken(null)
  }, [])

  // The Logout button: also ends the session in MCM, so a copy of the token
  // stops working. The browser forgets it even if MCM does not answer.
  const signOut = useCallback(() => {
    if (token) {
      authenticatedFetch('/api/v1/auth/logout', { method: 'POST', token, onUnauthorized: () => {} }).catch(() => {})
    }
    handleLogout()
  }, [token, handleLogout])

  useEffect(() => {
    if (!token) return

    let cancelled = false
    authenticatedFetch('/api/v1/auth/me', { token, onUnauthorized: handleLogout })
      .then(async (response) => {
        if (cancelled) return
        if (!response.ok) {
          throw new Error('Failed to verify session.')
        }
        const user = (await response.json()) as AdminUser
        if (!cancelled) {
          setRestoreFailed(false)
          setCurrentUser(user)
        }
      })
      .catch((error: unknown) => {
        // A 401 already logged out through onUnauthorized.
        if (!cancelled && !isUnauthorizedResponseError(error)) setRestoreFailed(true)
      })

    return () => {
      cancelled = true
    }
  }, [token, handleLogout, restoreAttempt])

  const retryRestore = useCallback(() => {
    setRestoreFailed(false)
    setRestoreAttempt((attempt) => attempt + 1)
  }, [])

  const refreshCurrentUser = useCallback(() => {
    if (!token) return
    let cancelled = false
    authenticatedFetch('/api/v1/auth/me', { token, onUnauthorized: handleLogout })
      .then(async (response) => {
        if (cancelled) return
        if (!response.ok) throw new Error('Failed to refresh session.')
        const user = (await response.json()) as AdminUser
        if (!cancelled) {
          setCurrentUser(user)
        }
      })
      .catch(() => {
        // Keep the user already loaded; only a 401 ends the session.
      })
    return () => {
      cancelled = true
    }
  }, [token, handleLogout])

  const isRestoring = token !== null && currentUser === null

  return { token, currentUser, isRestoring, restoreFailed, retryRestore, handleLogin, handleLogout, signOut, refreshCurrentUser }
}
