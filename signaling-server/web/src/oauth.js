import { clearPendingShare, isSharePath } from './shareReturn.js'

const OAUTH_TX_KEY = 'sharebridge.oauth2'
const OAUTH_CALLBACK_PATH = '/oauth2/callback'
const OAUTH_TX_TTL_MS = 10 * 60 * 1000
const OAUTH_REQUEST_TIMEOUT_MS = 30 * 1000
const CLOCK_SKEW_MS = 60 * 1000
const SANITIZE_ORIGIN = 'https://sharebridge.invalid'
const LINK_USER_HEADER = 'X-ShareBridge-Link-User'

const isNonEmpty = v => typeof v === 'string' && v.trim().length > 0

function sanitizePath(value, fallback) {
  if (typeof value !== 'string' || !value.startsWith('/') || value.startsWith('//') || /[\u0000-\u001f\u007f\\]/.test(value)) {
    return fallback
  }
  try {
    const parsed = new URL(value, SANITIZE_ORIGIN)
    return parsed.origin === SANITIZE_ORIGIN && parsed.pathname.startsWith('/') ? value : fallback
  } catch {
    return fallback
  }
}

function resolveStorage(provided, globalKey) {
  if (provided !== undefined) return provided
  try { return globalThis[globalKey] } catch { return null }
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
  return data && typeof data.message === 'string' && data.message.trim() ? data.message : fallback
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
  provider, purpose = 'signin', returnTo = '/account', fallbackPath = '/login', userId = '',
  fetchImpl = fetch, locationRef = location, storage, now = Date.now,
  timeoutMs = OAUTH_REQUEST_TIMEOUT_MS,
}) {
  if (purpose !== 'signin' && purpose !== 'link') throw new Error('Invalid sign-in request.')
  if (purpose === 'link' && !isNonEmpty(userId)) throw new Error('Account unavailable. Reload the page and try again.')

  const methods = await withTimeout(timeoutMs, signal => discoverMethods(fetchImpl, signal))
  const info = findOAuthProvider(methods, provider)
  if (!info) throw new Error('This sign-in provider is not available on this server.')

  const redirectURL = locationRef.origin + OAUTH_CALLBACK_PATH
  const url = buildAuthorizeURL(info, redirectURL)
  if (!isNonEmpty(info.state)) throw new Error('Provider returned an invalid request state.')
  if (!isNonEmpty(info.codeVerifier)) throw new Error('Provider returned an invalid PKCE verifier.')

  const tx = {
    provider, state: info.state, codeVerifier: info.codeVerifier, redirectURL, purpose,
    returnTo: sanitizePath(returnTo, '/account'),
    fallbackPath: sanitizePath(fallbackPath, purpose === 'link' ? '/account' : '/login'),
    userId: purpose === 'link' ? userId.trim() : '',
    createdAt: now(),
  }

  try {
    const store = resolveStorage(storage, 'sessionStorage')
    if (!store || typeof store.setItem !== 'function') throw new Error('unavailable')
    store.setItem(OAUTH_TX_KEY, JSON.stringify(tx))
  } catch {
    throw new Error('Unable to start sign-in because browser session storage is unavailable.')
  }

  locationRef.assign(url)
}

function parseTransaction(raw) {
  if (!raw) return null
  let tx
  try { tx = JSON.parse(raw) } catch { return null }
  if (!tx || typeof tx !== 'object') return null
  if (!isNonEmpty(tx.provider) || !isNonEmpty(tx.state) || !isNonEmpty(tx.codeVerifier) || !isNonEmpty(tx.redirectURL)) return null
  if (tx.purpose !== 'signin' && tx.purpose !== 'link') return null
  if (tx.purpose === 'link' && !isNonEmpty(tx.userId)) return null
  if (typeof tx.createdAt !== 'number' || !Number.isFinite(tx.createdAt)) return null
  return tx
}

export async function completeOAuthCallback({
  fetchImpl = fetch, locationRef = location, historyRef = history,
  storage, localStorageRef, now = Date.now, timeoutMs = OAUTH_REQUEST_TIMEOUT_MS,
} = {}) {
  const payload = parseOAuthCallback(locationRef.search)
  try { historyRef?.replaceState?.(null, '', locationRef.pathname) } catch {}

  let fallbackPath = '/login'
  try {
    const store = resolveStorage(storage, 'sessionStorage')
    let raw
    try {
      if (!store || typeof store.getItem !== 'function' || typeof store.removeItem !== 'function') throw new Error()
      raw = store.getItem(OAUTH_TX_KEY)
      store.removeItem(OAUTH_TX_KEY)
    } catch {
      throw new Error('Unable to finish sign-in because browser session storage is unavailable.')
    }

    const tx = parseTransaction(raw)
    if (!tx) throw new Error('This sign-in request expired or was already used. Please try again.')

    fallbackPath = sanitizePath(tx.fallbackPath, tx.purpose === 'link' ? '/account' : '/login')
    const returnTo = sanitizePath(tx.returnTo, '/account')
    const currentTime = now()
    if (currentTime - tx.createdAt > OAUTH_TX_TTL_MS || currentTime < tx.createdAt - CLOCK_SKEW_MS) {
      throw new Error('This sign-in request expired. Please try again.')
    }
    if (payload.state !== tx.state) throw new Error('The sign-in response did not match this request. Please try again.')
    if (payload.error) throw new Error(payload.errorDescription || ('Sign-in failed: ' + payload.error))
    if (!payload.code) throw new Error('Sign-in did not return an authorization code.')

    const localStore = resolveStorage(localStorageRef, 'localStorage')
    let authToken = ''
    if (tx.purpose === 'link') {
      try { authToken = localStore?.getItem?.('pb_token') || '' } catch {}
      if (!authToken) {
        fallbackPath = '/login'
        throw new Error('Your session expired. Sign in again to link this provider.')
      }
    }

    const result = await withTimeout(timeoutMs, signal => exchangeCode(
      fetchImpl, signal, authToken, tx.purpose === 'link' ? tx.userId : '',
      { provider: tx.provider, code: payload.code, codeVerifier: tx.codeVerifier, redirectURL: tx.redirectURL },
    ))
    if (tx.purpose === 'link') {
      if (result.record.id !== tx.userId) {
        throw new Error('This sign-in account is already linked to another ShareBridge account.')
      }
      let currentToken = ''
      try { currentToken = localStore?.getItem?.('pb_token') || '' } catch {}
      if (currentToken !== authToken) {
        if (!currentToken) fallbackPath = '/login'
        throw new Error('Your session changed while linking this provider.')
      }
    }

    try {
      if (!localStore || typeof localStore.setItem !== 'function') throw new Error()
      localStore.setItem('pb_token', result.token)
    } catch {
      throw new Error('Unable to save your session. Check browser storage settings and try again.')
    }

    if (isSharePath(returnTo)) clearPendingShare(store)
    return { ok: true, returnTo, token: result.token, record: result.record }
  } catch (error) {
    return { ok: false, message: error.message || 'Sign-in failed. Please try again.', fallbackPath }
  }
}
