import { clearPendingShare, isSharePath } from './shareReturn.js'

const OAUTH_TX_KEY = 'sharebridge.oauth2'
const OAUTH_CALLBACK_PATH = '/oauth2/callback'
const OAUTH_TX_TTL_MS = 10 * 60 * 1000
const OAUTH_REQUEST_TIMEOUT_MS = 30 * 1000
const CLOCK_SKEW_MS = 60 * 1000
const SANITIZE_ORIGIN = 'https://sharebridge.invalid'
const LINK_USER_HEADER = 'X-ShareBridge-Link-User'

function resolveStorage(provided, globalKey) {
  if (provided !== undefined) return provided
  try {
    return globalThis[globalKey]
  } catch {
    return null
  }
}

async function withTimeout(timeoutMs, run) {
  const controller = new AbortController()
  const { signal } = controller
  let timedOut = false
  const timer = setTimeout(() => {
    timedOut = true
    controller.abort(new Error('Sign-in timed out. Please try again.'))
  }, timeoutMs)
  const aborted = new Promise((_, reject) => {
    signal.addEventListener('abort', () => reject(signal.reason || new Error('Sign-in timed out. Please try again.')), { once: true })
  })
  try {
    return await Promise.race([run(signal), aborted])
  } catch (error) {
    if (timedOut) throw new Error('Sign-in timed out. Please try again.')
    throw error
  } finally {
    clearTimeout(timer)
  }
}

function sanitizePath(value, fallback) {
  if (typeof value !== 'string' || !value.startsWith('/') || value.startsWith('//')) return fallback
  if (/[\u0000-\u001f\u007f\\]/.test(value)) return fallback
  try {
    const parsed = new URL(value, SANITIZE_ORIGIN)
    if (parsed.origin !== SANITIZE_ORIGIN || !parsed.pathname.startsWith('/')) return fallback
    return value
  } catch {
    return fallback
  }
}

function isNonEmptyString(value) {
  return typeof value === 'string' && value.trim().length > 0
}

// PocketBase's auth-methods response returns each provider's authURL already
// containing state and PKCE params, ending with "&redirect_uri=".
export function buildAuthorizeURL(providerInfo, redirectURL) {
  if (!providerInfo || typeof providerInfo.authURL !== 'string' || !providerInfo.authURL) {
    throw new Error('Missing OAuth authorization URL.')
  }
  return `${providerInfo.authURL}${encodeURIComponent(redirectURL)}`
}

export function parseOAuthCallback(search) {
  const params = new URLSearchParams(search || '')
  return {
    code: params.get('code') || '',
    state: params.get('state') || '',
    error: params.get('error') || '',
    errorDescription: params.get('error_description') || '',
  }
}

export function oauthErrorMessage(data, fallback = 'Sign-in failed. Please try again.') {
  if (data && typeof data.message === 'string' && data.message.trim()) {
    return data.message
  }
  return fallback
}

export function findOAuthProvider(methods, name) {
  const oauth = methods?.oauth2
  if (oauth?.enabled === false || !Array.isArray(oauth?.providers)) return null
  return oauth.providers.find(entry => entry?.name === name) ?? null
}

export async function discoverMethods(fetchImpl = fetch, signal) {
  let response
  try {
    response = await fetchImpl('/api/collections/users/auth-methods', {
      headers: { Accept: 'application/json' }, signal,
    })
  } catch {
    throw new Error('Unable to load sign-in methods. Check your connection and try again.')
  }
  if (!response.ok) throw new Error('Unable to load sign-in methods. Please try again.')
  return response.json()
}

async function exchangeCode(fetchImpl, signal, token, linkUserId, body) {
  const headers = { 'Content-Type': 'application/json' }
  if (token) headers.Authorization = 'Bearer ' + token
  if (linkUserId) headers[LINK_USER_HEADER] = linkUserId
  let response
  try {
    response = await fetchImpl('/api/collections/users/auth-with-oauth2', {
      method: 'POST', headers, signal, body: JSON.stringify(body),
    })
  } catch (error) {
    if (signal?.aborted) throw signal.reason || error
    throw new Error('Unable to complete sign-in. Check your connection and try again.')
  }
  const data = await response.json().catch(() => null)
  if (!response.ok) throw new Error(oauthErrorMessage(data))
  if (typeof data?.token !== 'string' || !data.token) {
    throw new Error('Sign-in failed: the server did not return a session token.')
  }
  if (typeof data.record?.id !== 'string' || !data.record.id) {
    throw new Error('Sign-in failed: the server did not return an account record.')
  }
  return { token: data.token, record: data.record }
}

export async function startOAuthRedirect({
  provider,
  purpose = 'signin',
  returnTo = '/account',
  fallbackPath = '/login',
  userId = '',
  fetchImpl = fetch,
  locationRef = location,
  storage,
  now = Date.now,
  timeoutMs = OAUTH_REQUEST_TIMEOUT_MS,
}) {
  if (purpose !== 'signin' && purpose !== 'link') {
    throw new Error('Invalid sign-in request.')
  }
  if (purpose === 'link' && !isNonEmptyString(userId)) {
    throw new Error('Account unavailable. Reload the page and try again.')
  }

  const safeReturnTo = sanitizePath(returnTo, '/account')
  const safeFallbackPath = sanitizePath(fallbackPath, purpose === 'link' ? '/account' : '/login')

  const methods = await withTimeout(timeoutMs, signal => discoverMethods(fetchImpl, signal))
  const info = findOAuthProvider(methods, provider)
  if (!info) throw new Error('This sign-in provider is not available on this server.')

  const redirectURL = locationRef.origin + OAUTH_CALLBACK_PATH
  const url = buildAuthorizeURL(info, redirectURL)
  if (!isNonEmptyString(info.state)) throw new Error('Provider returned an invalid request state.')
  if (!isNonEmptyString(info.codeVerifier)) throw new Error('Provider returned an invalid PKCE verifier.')

  const tx = {
    provider,
    state: info.state,
    codeVerifier: info.codeVerifier,
    redirectURL,
    purpose,
    returnTo: safeReturnTo,
    fallbackPath: safeFallbackPath,
    userId: purpose === 'link' ? userId.trim() : '',
    createdAt: now(),
  }

  try {
    const resolvedStorage = resolveStorage(storage, 'sessionStorage')
    if (!resolvedStorage || typeof resolvedStorage.setItem !== 'function') throw new Error('unavailable')
    resolvedStorage.setItem(OAUTH_TX_KEY, JSON.stringify(tx))
  } catch {
    throw new Error('Unable to start sign-in because browser session storage is unavailable.')
  }

  locationRef.assign(url)
}

function parseTransaction(raw) {
  if (!raw) return null
  let tx
  try {
    tx = JSON.parse(raw)
  } catch {
    return null
  }
  if (!tx || typeof tx !== 'object') return null
  if (
    !isNonEmptyString(tx.provider) ||
    !isNonEmptyString(tx.state) ||
    !isNonEmptyString(tx.codeVerifier) ||
    !isNonEmptyString(tx.redirectURL)
  ) {
    return null
  }
  if (tx.purpose !== 'signin' && tx.purpose !== 'link') return null
  if (tx.purpose === 'link' && !isNonEmptyString(tx.userId)) return null
  if (typeof tx.createdAt !== 'number' || !Number.isFinite(tx.createdAt)) return null
  return tx
}

export async function completeOAuthCallback({
  fetchImpl = fetch,
  locationRef = location,
  historyRef = history,
  storage,
  localStorageRef,
  now = Date.now,
  timeoutMs = OAUTH_REQUEST_TIMEOUT_MS,
} = {}) {
  const payload = parseOAuthCallback(locationRef.search)
  try {
    historyRef?.replaceState?.(null, '', locationRef.pathname)
  } catch {}

  const resolvedStorage = resolveStorage(storage, 'sessionStorage')
  let raw = null
  try {
    if (!resolvedStorage || typeof resolvedStorage.getItem !== 'function' || typeof resolvedStorage.removeItem !== 'function') {
      throw new Error('unavailable')
    }
    raw = resolvedStorage.getItem(OAUTH_TX_KEY)
    resolvedStorage.removeItem(OAUTH_TX_KEY)
  } catch {
    return {
      ok: false,
      message: 'Unable to finish sign-in because browser session storage is unavailable.',
      fallbackPath: '/login',
    }
  }

  const tx = parseTransaction(raw)
  if (!tx) {
    return {
      ok: false,
      message: 'This sign-in request expired or was already used. Please try again.',
      fallbackPath: '/login',
    }
  }

  const fallbackPath = sanitizePath(tx.fallbackPath, tx.purpose === 'link' ? '/account' : '/login')
  const returnTo = sanitizePath(tx.returnTo, '/account')

  const currentTime = now()
  if (currentTime - tx.createdAt > OAUTH_TX_TTL_MS || currentTime < tx.createdAt - CLOCK_SKEW_MS) {
    return {
      ok: false,
      message: 'This sign-in request expired. Please try again.',
      fallbackPath,
    }
  }

  if (payload.state !== tx.state) {
    return {
      ok: false,
      message: 'The sign-in response did not match this request. Please try again.',
      fallbackPath,
    }
  }

  if (payload.error) {
    return {
      ok: false,
      message: payload.errorDescription || ('Sign-in failed: ' + payload.error),
      fallbackPath,
    }
  }

  if (!payload.code) {
    return {
      ok: false,
      message: 'Sign-in did not return an authorization code.',
      fallbackPath,
    }
  }

  const resolvedLocalStorage = resolveStorage(localStorageRef, 'localStorage')
  let authToken = ''
  if (tx.purpose === 'link') {
    try {
      authToken = resolvedLocalStorage?.getItem?.('pb_token') || ''
    } catch {
      authToken = ''
    }
    if (!authToken) {
      return {
        ok: false,
        message: 'Your session expired. Sign in again to link this provider.',
        fallbackPath: '/login',
      }
    }
  }

  let result
  try {
    result = await withTimeout(timeoutMs, signal => exchangeCode(
      fetchImpl,
      signal,
      authToken,
      tx.purpose === 'link' ? tx.userId : '',
      {
        provider: tx.provider,
        code: payload.code,
        codeVerifier: tx.codeVerifier,
        redirectURL: tx.redirectURL,
      },
    ))
  } catch (error) {
    return {
      ok: false,
      message: error.message || 'Sign-in failed. Please try again.',
      fallbackPath,
    }
  }

  if (tx.purpose === 'link' && result.record.id !== tx.userId) {
    return {
      ok: false,
      message: 'This sign-in account is already linked to another ShareBridge account.',
      fallbackPath,
    }
  }

  try {
    if (!resolvedLocalStorage || typeof resolvedLocalStorage.setItem !== 'function') throw new Error('unavailable')
    resolvedLocalStorage.setItem('pb_token', result.token)
  } catch {
    return {
      ok: false,
      message: 'Unable to save your session. Check browser storage settings and try again.',
      fallbackPath,
    }
  }

  if (isSharePath(returnTo)) {
    clearPendingShare(resolvedStorage)
  }

  return { ok: true, returnTo, token: result.token, record: result.record }
}
