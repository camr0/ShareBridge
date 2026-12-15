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

export function findOAuthProvider(authMethods, name) {
  const oauth2 = authMethods && typeof authMethods === 'object' ? authMethods.oauth2 : null
  if (!oauth2 || oauth2.enabled === false) {
    return null
  }
  const providers = oauth2.providers
  if (!Array.isArray(providers)) {
    return null
  }
  return (
    providers.find(
      (provider) => provider && typeof provider === 'object' && provider.name === name,
    ) || null
  )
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

  // The single timeout deadline, popup-close polling and message listener all
  // start right after the popup opens so they cover discovery as well as the
  // callback wait. Every failure path runs abortFlow, which centralizes
  // cleanup and closes the popup.
  const abortController = typeof AbortController !== 'undefined' ? new AbortController() : null
  let finished = false
  let abortReason = null
  let timeoutTimer = null
  let closePoll = null
  let closeGraceTimer = null
  let onMessage = null
  let rejectInterrupted = null
  let resolveCallback = null
  let rejectCallback = null
  let callbackReady = false
  let callbackExpectedState = ''

  const interrupted = new Promise((_, reject) => {
    rejectInterrupted = reject
  })
  interrupted.catch(() => {})

  const callbackPromise = new Promise((resolve, reject) => {
    resolveCallback = resolve
    rejectCallback = reject
  })
  callbackPromise.catch(() => {})

  const cleanup = () => {
    if (timeoutTimer !== null) clearTimeout(timeoutTimer)
    if (closePoll !== null) clearInterval(closePoll)
    if (closeGraceTimer !== null) clearTimeout(closeGraceTimer)
    if (onMessage) win.removeEventListener('message', onMessage)
    timeoutTimer = null
    closePoll = null
    closeGraceTimer = null
    onMessage = null
  }

  const abortFlow = (error) => {
    if (finished) return abortReason
    finished = true
    abortReason = error
    cleanup()
    rejectInterrupted(error)
    if (abortController) abortController.abort()
    if (!popup.closed) closePopup(popup)
    return error
  }

  onMessage = (event) => {
    if (finished) return
    if (!event || event.origin !== loc.origin) return
    const data = event.data
    if (!data || data.type !== OAUTH_MESSAGE_TYPE) return
    if (!callbackReady) return
    if (data.state !== callbackExpectedState) {
      rejectCallback(new Error('The sign-in response did not match this request. Please try again.'))
      return
    }
    callbackReady = false
    if (closePoll !== null) {
      clearInterval(closePoll)
      closePoll = null
    }
    if (closeGraceTimer !== null) {
      clearTimeout(closeGraceTimer)
      closeGraceTimer = null
    }
    // The opener closes the popup once it has accepted and validated the
    // callback message. The callback page only self-closes after a delay, so
    // the popup-close poll can never beat a queued message to the punch.
    closePopup(popup)
    resolveCallback(data)
  }
  win.addEventListener('message', onMessage)

  timeoutTimer = setTimeout(() => {
    abortFlow(new Error('Sign-in timed out. Please try again.'))
  }, timeoutMs)

  closePoll = setInterval(() => {
    if (!popup.closed) return
    if (closePoll !== null) {
      clearInterval(closePoll)
      closePoll = null
    }
    if (closeGraceTimer !== null) return
    // The popup closed, but its callback message may already be queued in the
    // opener's event loop. Wait a short grace period for it before failing.
    closeGraceTimer = setTimeout(() => {
      closeGraceTimer = null
      abortFlow(new Error('The sign-in window was closed before completing sign-in.'))
    }, POPUP_CLOSE_GRACE_MS)
  }, 400)

  const raceInterrupt = (promise) => Promise.race([promise, interrupted])

  try {
    const discoveryOptions = { headers: { Accept: 'application/json' } }
    if (abortController) discoveryOptions.signal = abortController.signal

    let methodsResponse
    try {
      methodsResponse = await raceInterrupt(
        Promise.resolve(fetchFn('/api/collections/users/auth-methods', discoveryOptions)),
      )
    } catch {
      if (finished) throw abortReason
      throw abortFlow(
        new Error('Unable to load sign-in methods. Check your connection and try again.'),
      )
    }
    if (!methodsResponse || !methodsResponse.ok) {
      throw abortFlow(new Error('Unable to load sign-in methods. Please try again.'))
    }

    let authMethods
    try {
      authMethods = await raceInterrupt(Promise.resolve(methodsResponse.json()))
    } catch {
      if (finished) throw abortReason
      throw abortFlow(new Error('Unable to load sign-in methods. Please try again.'))
    }

    let providerInfo = null
    try {
      providerInfo = findOAuthProvider(authMethods, provider)
    } catch {
      providerInfo = null
    }
    if (!providerInfo) {
      throw abortFlow(new Error('This sign-in provider is not available on this server.'))
    }

    const redirectURL = `${loc.origin}${OAUTH_CALLBACK_PATH}`
    let authorizeURL
    try {
      authorizeURL = buildAuthorizeURL(providerInfo, redirectURL)
    } catch (error) {
      throw abortFlow(error)
    }
    // The provider state is what ties the callback to this request; without a
    // usable state value state matching would be silently skipped.
    if (typeof providerInfo.state !== 'string' || !providerInfo.state.trim()) {
      throw abortFlow(
        new Error(
          'Unable to start sign-in: the sign-in provider returned an invalid request state. Please try again.',
        ),
      )
    }
    if (
      providerInfo.codeVerifier !== undefined &&
      providerInfo.codeVerifier !== null &&
      typeof providerInfo.codeVerifier !== 'string'
    ) {
      throw abortFlow(
        new Error(
          'Unable to start sign-in: the sign-in provider returned an invalid PKCE verifier. Please try again.',
        ),
      )
    }
    try {
      if (popup.location && typeof popup.location === 'object') {
        popup.location.href = authorizeURL
      } else {
        popup.location = authorizeURL
      }
    } catch {
      throw abortFlow(new Error('Unable to open the sign-in window. Please try again.'))
    }

    callbackExpectedState = providerInfo.state
    callbackReady = true

    let callbackPayload
    try {
      callbackPayload = await raceInterrupt(callbackPromise)
    } catch (error) {
      if (finished) throw abortReason
      throw abortFlow(error)
    }

    if (callbackPayload.error) {
      throw abortFlow(
        new Error(
          callbackPayload.errorDescription || `Sign-in failed: ${callbackPayload.error}`,
        ),
      )
    }
    if (!callbackPayload.code) {
      throw abortFlow(
        new Error('Sign-in did not return an authorization code. Please try again.'),
      )
    }

    const headers = { 'Content-Type': 'application/json' }
    if (token) headers.Authorization = `Bearer ${token}`
    const authOptions = {
      method: 'POST',
      headers,
      body: JSON.stringify({
        provider,
        code: callbackPayload.code,
        codeVerifier: providerInfo.codeVerifier,
        redirectURL,
      }),
    }
    if (abortController) authOptions.signal = abortController.signal

    let authResponse
    try {
      authResponse = await raceInterrupt(
        Promise.resolve(fetchFn('/api/collections/users/auth-with-oauth2', authOptions)),
      )
    } catch {
      if (finished) throw abortReason
      throw abortFlow(
        new Error('Unable to complete sign-in. Check your connection and try again.'),
      )
    }

    let data = {}
    let jsonFailed = false
    try {
      const parsed = await raceInterrupt(Promise.resolve(authResponse.json()))
      if (parsed && typeof parsed === 'object') data = parsed
    } catch {
      if (finished) throw abortReason
      jsonFailed = true
    }
    if (!authResponse.ok) {
      throw abortFlow(new Error(oauthErrorMessage(data, 'Sign-in failed. Please try again.')))
    }
    if (jsonFailed) {
      throw abortFlow(
        new Error('Unable to complete sign-in. Check your connection and try again.'),
      )
    }
    if (typeof data.token !== 'string' || !data.token) {
      throw abortFlow(
        new Error('Sign-in failed: the server did not return a session token. Please try again.'),
      )
    }
    if (
      !data.record ||
      typeof data.record !== 'object' ||
      Array.isArray(data.record) ||
      typeof data.record.id !== 'string' ||
      !data.record.id
    ) {
      throw abortFlow(
        new Error('Sign-in failed: the server did not return an account record. Please try again.'),
      )
    }

    finished = true
    cleanup()
    return { token: data.token, record: data.record }
  } catch (error) {
    if (!finished) abortFlow(error)
    throw finished && abortReason ? abortReason : error
  }
}
