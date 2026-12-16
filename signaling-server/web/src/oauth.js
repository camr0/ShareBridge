const OAUTH_MESSAGE_TYPE = 'sharebridge:oauth2'
const OAUTH_CALLBACK_PATH = '/oauth2/callback'
// How long the opener tolerates a closed popup before failing, so a callback
// message that was posted just before the popup closed can still be delivered
// and accepted.
const POPUP_CLOSE_GRACE_MS = 250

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

export function relayOAuthCallback(win) {
  const payload = parseOAuthCallback(win.location.search)
  const failure = payload.error && ('Sign-in failed: ' + (payload.errorDescription || payload.error))
  if (win.opener && !win.opener.closed) {
    try {
      win.opener.postMessage({ type: OAUTH_MESSAGE_TYPE, ...payload }, win.location.origin)
      // Only the opener can confirm that the code exchange succeeded.
      win.setTimeout(() => win.close(), 1500)
      return failure || 'Return to ShareBridge to finish signing in.'
    } catch {
      // The opener may have gone away during navigation.
    }
  }
  return failure || 'Unable to finish sign-in. Return to ShareBridge and try again.'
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

async function exchangeCode(fetchImpl, signal, token, body) {
  const headers = { 'Content-Type': 'application/json' }
  if (token) headers.Authorization = 'Bearer ' + token
  const response = await fetchImpl('/api/collections/users/auth-with-oauth2', {
    method: 'POST', headers, signal, body: JSON.stringify(body),
  })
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

export async function signInWithOAuth({
  provider, token, fetchImpl = fetch, windowRef: win = window,
  locationRef: loc = location, timeoutMs = 120000,
}) {
  // Opening before the first await preserves the browser's user activation.
  const popup = win.open('about:blank', '_blank', 'width=520,height=640')
  if (!popup) throw new Error('The sign-in window was blocked. Allow pop-ups and try again.')

  const controller = new AbortController()
  const { signal } = controller
  let onMessage, grace
  const interrupted = new Promise((_, reject) => {
    signal.addEventListener('abort', () => reject(signal.reason), { once: true })
  })
  const deadline = setTimeout(() => controller.abort(new Error('Sign-in timed out. Please try again.')), timeoutMs)
  const poll = setInterval(() => {
    if (!popup.closed) return
    clearInterval(poll)
    // A message can still be queued when the popup closes.
    grace = setTimeout(() => controller.abort(new Error(
      'The sign-in window was closed before completing sign-in.',
    )), POPUP_CLOSE_GRACE_MS)
  }, 400)

  function stopWatchingPopup() {
    clearInterval(poll)
    clearTimeout(grace)
    if (onMessage) win.removeEventListener('message', onMessage)
    try { popup.close() } catch {}
  }

  let callback, codeVerifier
  const redirectURL = loc.origin + OAUTH_CALLBACK_PATH
  try {
    try {
      const methods = await Promise.race([discoverMethods(fetchImpl, signal), interrupted])
      const info = findOAuthProvider(methods, provider)
      if (!info) throw new Error('This sign-in provider is not available on this server.')
      const url = buildAuthorizeURL(info, redirectURL)
      if (typeof info.state !== 'string' || !info.state.trim()) throw new Error('Provider returned an invalid request state.')
      codeVerifier = info.codeVerifier
      if (typeof codeVerifier !== 'string' || !codeVerifier.trim()) throw new Error('Provider returned an invalid PKCE verifier.')

      const message = new Promise((resolve, reject) => {
        onMessage = ({ origin, source, data }) => {
          if (source !== popup || origin !== loc.origin || data?.type !== OAUTH_MESSAGE_TYPE) return
          if (data.state !== info.state) return reject(new Error('The sign-in response did not match this request.'))
          resolve(data)
        }
        win.addEventListener('message', onMessage)
        popup.location.href = url
      })
      callback = await Promise.race([message, interrupted])
    } finally {
      stopWatchingPopup()
    }
    if (callback.error) throw new Error(callback.errorDescription || 'Sign-in failed: ' + callback.error)
    if (!callback.code) throw new Error('Sign-in did not return an authorization code.')
    return await Promise.race([
      exchangeCode(fetchImpl, signal, token, { provider, code: callback.code, codeVerifier, redirectURL }),
      interrupted,
    ])
  } finally {
    clearTimeout(deadline)
  }
}
