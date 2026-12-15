const OAUTH_MESSAGE_TYPE = 'sharebridge:oauth2'
const OAUTH_CALLBACK_PATH = '/oauth2/callback'

// PocketBase's auth-methods response returns each provider's authURL already
// containing state and PKCE params, ending with "&redirect_uri=".
export function buildAuthorizeURL(providerInfo, redirectURL) {
  if (!providerInfo || !providerInfo.authURL) {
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

export function findOAuthProvider(authMethods, name) {
  if (!authMethods || !authMethods.oauth2 || authMethods.oauth2.enabled === false) {
    return null
  }
  const providers = authMethods.oauth2.providers || []
  return providers.find((provider) => provider.name === name) || null
}

function waitForOAuthCallback({ win, loc, popup, expectedState, timeoutMs }) {
  return new Promise((resolve, reject) => {
    let settled = false
    let timer = null
    let closePoll = null

    const cleanup = () => {
      if (settled) return
      settled = true
      win.removeEventListener('message', onMessage)
      if (timer !== null) clearTimeout(timer)
      if (closePoll !== null) clearInterval(closePoll)
    }

    function onMessage(event) {
      if (!event || event.origin !== loc.origin) return
      const data = event.data
      if (!data || data.type !== OAUTH_MESSAGE_TYPE) return
      if (expectedState && data.state !== expectedState) {
        cleanup()
        reject(new Error('The sign-in response did not match this request. Please try again.'))
        return
      }
      cleanup()
      resolve(data)
    }

    timer = setTimeout(() => {
      cleanup()
      try { popup.close() } catch {}
      reject(new Error('Sign-in timed out. Please try again.'))
    }, timeoutMs)

    closePoll = setInterval(() => {
      if (!popup.closed) return
      cleanup()
      reject(new Error('The sign-in window was closed before completing sign-in.'))
    }, 400)

    win.addEventListener('message', onMessage)
  })
}

function closePopup(popup) {
  try {
    popup.close()
  } catch {}
}

export async function signInWithOAuth({
  provider,
  token,
  fetchImpl,
  windowRef,
  locationRef,
  timeoutMs = 120000,
} = {}) {
  const fetchFn = fetchImpl || ((...args) => fetch(...args))
  const win = windowRef || (typeof window !== 'undefined' ? window : null)
  const loc = locationRef || (typeof location !== 'undefined' ? location : null)

  if (!provider) throw new Error('A sign-in provider is required.')
  if (!win || typeof win.open !== 'function') {
    throw new Error('Sign-in pop-ups are not available in this browser.')
  }
  if (!loc || !loc.origin) throw new Error('Unable to determine the site origin.')

  // Open the popup synchronously, before any await, so it is allowed by the
  // browser's transient user-activation rules. It is navigated once the
  // provider metadata has loaded.
  const popup = win.open(
    'about:blank',
    'sharebridge-oauth2',
    'width=520,height=640,menubar=no,toolbar=no,location=yes,status=no',
  )
  if (!popup) {
    throw new Error('The sign-in window was blocked. Allow pop-ups for this site and try again.')
  }

  let methodsResponse
  try {
    methodsResponse = await fetchFn('/api/collections/users/auth-methods', {
      headers: { Accept: 'application/json' },
    })
  } catch {
    closePopup(popup)
    throw new Error('Unable to load sign-in methods. Check your connection and try again.')
  }
  if (!methodsResponse.ok) {
    closePopup(popup)
    throw new Error('Unable to load sign-in methods. Please try again.')
  }
  let authMethods
  try {
    authMethods = await methodsResponse.json()
  } catch {
    closePopup(popup)
    throw new Error('Unable to load sign-in methods. Please try again.')
  }
  const providerInfo = findOAuthProvider(authMethods, provider)
  if (!providerInfo) {
    closePopup(popup)
    throw new Error('This sign-in provider is not available on this server.')
  }

  const redirectURL = `${loc.origin}${OAUTH_CALLBACK_PATH}`
  let authorizeURL
  try {
    authorizeURL = buildAuthorizeURL(providerInfo, redirectURL)
  } catch (error) {
    closePopup(popup)
    throw error
  }
  try {
    if (popup.location && typeof popup.location === 'object') {
      popup.location.href = authorizeURL
    } else {
      popup.location = authorizeURL
    }
  } catch {
    closePopup(popup)
    throw new Error('Unable to open the sign-in window. Please try again.')
  }

  const callbackPayload = await waitForOAuthCallback({
    win,
    loc,
    popup,
    expectedState: providerInfo.state,
    timeoutMs,
  })

  if (callbackPayload.error) {
    throw new Error(
      callbackPayload.errorDescription || `Sign-in failed: ${callbackPayload.error}`,
    )
  }
  if (!callbackPayload.code) {
    throw new Error('Sign-in did not return an authorization code. Please try again.')
  }

  const headers = { 'Content-Type': 'application/json' }
  if (token) headers.Authorization = `Bearer ${token}`

  let authResponse
  try {
    authResponse = await fetchFn('/api/collections/users/auth-with-oauth2', {
      method: 'POST',
      headers,
      body: JSON.stringify({
        provider,
        code: callbackPayload.code,
        codeVerifier: providerInfo.codeVerifier,
        redirectURL,
      }),
    })
  } catch {
    throw new Error('Unable to complete sign-in. Check your connection and try again.')
  }

  const data = await authResponse.json().catch(() => ({}))
  if (!authResponse.ok) {
    throw new Error(oauthErrorMessage(data, 'Sign-in failed. Please try again.'))
  }

  return { token: data.token, record: data.record }
}
