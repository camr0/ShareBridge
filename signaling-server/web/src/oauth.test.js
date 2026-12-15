import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  buildAuthorizeURL,
  findOAuthProvider,
  oauthErrorMessage,
  parseOAuthCallback,
  signInWithOAuth,
} from './oauth.js'

const ORIGIN = 'https://sharebridge.test'

function jsonResponse(data, { ok = true, status = 200 } = {}) {
  return { ok, status, json: async () => data }
}

function createFakeWindow({ onOpen } = {}) {
  const listeners = new Set()
  const popup = {
    closed: false,
    closeCalls: 0,
    location: { href: 'about:blank' },
    close() {
      this.closed = true
      this.closeCalls += 1
    },
  }
  const win = {
    listeners,
    popup,
    lastOpen: null,
    open(url, name, features) {
      this.lastOpen = { url, name, features }
      if (onOpen) onOpen({ url, win, popup })
      return popup
    },
    addEventListener(type, fn) {
      if (type === 'message') listeners.add(fn)
    },
    removeEventListener(type, fn) {
      if (type === 'message') listeners.delete(fn)
    },
    dispatchMessage(data, origin = ORIGIN) {
      for (const listener of [...listeners]) listener({ origin, data })
    },
  }
  return win
}

// Messages arrive after the popup is navigated and the listener is attached.
function dispatchSoon(win, data, origin = ORIGIN) {
  setTimeout(() => win.dispatchMessage(data, origin), 0)
}

function validCallbackWindow() {
  return createFakeWindow({
    onOpen: ({ win: w }) => {
      dispatchSoon(w, { type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' })
    },
  })
}

function authMethodsWithGoogle() {
  return {
    password: { enabled: true, identityFields: ['email'] },
    oauth2: {
      enabled: true,
      providers: [
        {
          name: 'google',
          displayName: 'Google',
          state: 'state-123',
          authURL: 'https://accounts.google.com/o/oauth2/v2/auth?state=state-123&redirect_uri=',
          codeVerifier: 'verifier-abc',
        },
      ],
    },
  }
}

test('buildAuthorizeURL appends the encoded redirect URL to the provider auth URL', () => {
  const providerInfo = {
    authURL: 'https://accounts.google.com/o/oauth2/v2/auth?state=abc&code_challenge=xyz&redirect_uri=',
  }
  const redirectURL = `${ORIGIN}/oauth2/callback`
  assert.equal(
    buildAuthorizeURL(providerInfo, redirectURL),
    `${providerInfo.authURL}${encodeURIComponent(redirectURL)}`,
  )
})

test('buildAuthorizeURL encodes special characters in the redirect URL', () => {
  const providerInfo = { authURL: 'https://github.com/login/oauth/authorize?state=s&redirect_uri=' }
  const redirectURL = `${ORIGIN}/oauth2/callback?next=/account&x=1`
  const url = buildAuthorizeURL(providerInfo, redirectURL)
  assert.equal(url, `${providerInfo.authURL}${encodeURIComponent(redirectURL)}`)
  assert.ok(!url.includes('redirect_uri=https://'))
})

test('buildAuthorizeURL rejects missing auth URL', () => {
  assert.throws(() => buildAuthorizeURL({}, `${ORIGIN}/oauth2/callback`), /Missing OAuth authorization URL/)
})

test('parseOAuthCallback extracts code, state, and error fields', () => {
  assert.deepEqual(parseOAuthCallback('?code=abc123&state=xyz789'), {
    code: 'abc123',
    state: 'xyz789',
    error: '',
    errorDescription: '',
  })

  assert.deepEqual(
    parseOAuthCallback('?error=access_denied&error_description=User%20denied'),
    { code: '', state: '', error: 'access_denied', errorDescription: 'User denied' },
  )

  assert.deepEqual(parseOAuthCallback(''), {
    code: '',
    state: '',
    error: '',
    errorDescription: '',
  })
})

test('findOAuthProvider only returns configured, enabled providers', () => {
  const methods = authMethodsWithGoogle()
  assert.equal(findOAuthProvider(methods, 'google').name, 'google')
  assert.equal(findOAuthProvider(methods, 'github'), null)
  assert.equal(findOAuthProvider({ oauth2: { enabled: false, providers: methods.oauth2.providers } }, 'google'), null)
  assert.equal(findOAuthProvider(null, 'google'), null)
})

test('oauthErrorMessage prefers server message and falls back', () => {
  assert.equal(oauthErrorMessage({ message: 'Failed to authenticate.' }), 'Failed to authenticate.')
  assert.equal(oauthErrorMessage({}, 'Fallback'), 'Fallback')
  assert.equal(oauthErrorMessage(null, 'Fallback'), 'Fallback')
})

test('signInWithOAuth runs the popup flow and links with the current token', async () => {
  const fetchCalls = []
  const fetchImpl = async (url, options = {}) => {
    fetchCalls.push({ url, options })
    if (url === '/api/collections/users/auth-methods') {
      return jsonResponse(authMethodsWithGoogle())
    }
    if (url === '/api/collections/users/auth-with-oauth2') {
      return jsonResponse({ token: 'new-jwt', record: { id: 'user-1', email: 'a@example.com' } })
    }
    throw new Error(`unexpected fetch: ${url}`)
  }

  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      dispatchSoon(w, { type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' })
    },
  })

  const result = await signInWithOAuth({
    provider: 'google',
    token: 'existing-jwt',
    fetchImpl,
    windowRef: win,
    locationRef: { origin: ORIGIN },
  })

  assert.deepEqual(result, {
    token: 'new-jwt',
    record: { id: 'user-1', email: 'a@example.com' },
  })

  const redirectURL = `${ORIGIN}/oauth2/callback`
  assert.equal(win.lastOpen.url, 'about:blank')
  assert.equal(
    win.popup.location.href,
    `https://accounts.google.com/o/oauth2/v2/auth?state=state-123&redirect_uri=${encodeURIComponent(redirectURL)}`,
  )

  assert.equal(fetchCalls.length, 2)
  const authCall = fetchCalls[1]
  assert.equal(authCall.options.method, 'POST')
  assert.equal(authCall.options.headers.Authorization, 'Bearer existing-jwt')
  assert.deepEqual(JSON.parse(authCall.options.body), {
    provider: 'google',
    code: 'auth-code',
    codeVerifier: 'verifier-abc',
    redirectURL,
  })
})

test('signInWithOAuth omits Authorization when signing in without a token', async () => {
  const fetchCalls = []
  const fetchImpl = async (url, options = {}) => {
    fetchCalls.push({ url, options })
    if (url === '/api/collections/users/auth-methods') {
      return jsonResponse(authMethodsWithGoogle())
    }
    return jsonResponse({ token: 'jwt', record: { id: 'user-1' } })
  }
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      dispatchSoon(w, { type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' })
    },
  })

  await signInWithOAuth({
    provider: 'google',
    fetchImpl,
    windowRef: win,
    locationRef: { origin: ORIGIN },
  })

  const authCall = fetchCalls[1]
  assert.equal(authCall.options.headers.Authorization, undefined)
})

test('signInWithOAuth opens the popup synchronously before auth-methods resolves', async () => {
  let resolveAuthMethods
  const fetchImpl = async (url) => {
    if (url === '/api/collections/users/auth-methods') {
      return new Promise((resolve) => {
        resolveAuthMethods = resolve
      })
    }
    return jsonResponse({ token: 'jwt', record: { id: 'user-1' } })
  }
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      dispatchSoon(w, { type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' })
    },
  })

  const pending = signInWithOAuth({
    provider: 'google',
    fetchImpl,
    windowRef: win,
    locationRef: { origin: ORIGIN },
  })

  // The popup must already exist while the metadata request is still pending.
  assert.ok(win.lastOpen, 'popup should be opened before any await')
  assert.equal(win.lastOpen.url, 'about:blank')
  assert.equal(win.popup.location.href, 'about:blank')
  assert.equal(win.popup.closed, false)

  resolveAuthMethods(jsonResponse(authMethodsWithGoogle()))
  await pending

  const redirectURL = `${ORIGIN}/oauth2/callback`
  assert.equal(
    win.popup.location.href,
    `https://accounts.google.com/o/oauth2/v2/auth?state=state-123&redirect_uri=${encodeURIComponent(redirectURL)}`,
  )
})

test('signInWithOAuth rejects when the provider is not configured and closes the popup', async () => {
  const fetchImpl = async () => jsonResponse({ oauth2: { enabled: false, providers: [] }, password: { enabled: true } })
  const win = createFakeWindow()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /not available on this server/,
  )
  assert.ok(win.lastOpen)
  assert.equal(win.popup.closed, true)
  assert.equal(win.popup.closeCalls, 1)
  assert.equal(win.popup.location.href, 'about:blank')
})

test('signInWithOAuth rejects when the popup is blocked', async () => {
  let fetchCalled = false
  const fetchImpl = async () => {
    fetchCalled = true
    return jsonResponse(authMethodsWithGoogle())
  }
  const win = createFakeWindow()
  win.open = () => null
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /blocked/,
  )
  assert.equal(fetchCalled, false)
})

test('signInWithOAuth closes the popup when auth-methods fails to load', async () => {
  const fetchImpl = async () => {
    throw new Error('network down')
  }
  const win = createFakeWindow()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /Unable to load sign-in methods\. Check your connection and try again\./,
  )
  assert.equal(win.popup.closed, true)
  assert.equal(win.popup.closeCalls, 1)
})

test('signInWithOAuth closes the popup when auth-methods returns an error response', async () => {
  const fetchImpl = async () => jsonResponse({ message: 'error' }, { ok: false, status: 500 })
  const win = createFakeWindow()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /Unable to load sign-in methods\. Please try again\./,
  )
  assert.equal(win.popup.closed, true)
  assert.equal(win.popup.closeCalls, 1)
})

test('signInWithOAuth rejects a callback whose state does not match', async () => {
  const fetchImpl = async () => jsonResponse(authMethodsWithGoogle())
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      dispatchSoon(w, { type: 'sharebridge:oauth2', code: 'auth-code', state: 'wrong-state', error: '' })
    },
  })
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /did not match/,
  )
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth surfaces provider errors from the callback', async () => {
  const fetchImpl = async () => jsonResponse(authMethodsWithGoogle())
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      dispatchSoon(w, {
        type: 'sharebridge:oauth2',
        code: '',
        state: 'state-123',
        error: 'access_denied',
        errorDescription: 'User denied access',
      })
    },
  })
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /User denied access/,
  )
})

test('signInWithOAuth surfaces auth-with-oauth2 server errors', async () => {
  const fetchImpl = async (url) => {
    if (url === '/api/collections/users/auth-methods') return jsonResponse(authMethodsWithGoogle())
    return jsonResponse(
      { message: 'This sign-in account is already linked to another ShareBridge account.' },
      { ok: false, status: 409 },
    )
  }
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      dispatchSoon(w, { type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' })
    },
  })
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      token: 'existing-jwt',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /already linked to another ShareBridge account/,
  )
})

test('signInWithOAuth ignores messages from other origins', async () => {
  const fetchImpl = async (url) => {
    if (url === '/api/collections/users/auth-methods') return jsonResponse(authMethodsWithGoogle())
    return jsonResponse({ token: 'jwt', record: { id: 'user-1' } })
  }
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      setTimeout(() => {
        w.dispatchMessage({ type: 'sharebridge:oauth2', code: 'evil', state: 'state-123' }, 'https://evil.test')
        w.dispatchMessage({ type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' }, ORIGIN)
      }, 0)
    },
  })
  const result = await signInWithOAuth({
    provider: 'google',
    fetchImpl,
    windowRef: win,
    locationRef: { origin: ORIGIN },
  })
  assert.equal(result.token, 'jwt')
})

test('signInWithOAuth rejects when the popup is closed early and cleans up', async () => {
  const fetchImpl = async () => jsonResponse(authMethodsWithGoogle())
  const win = createFakeWindow({
    onOpen: ({ popup }) => {
      popup.closed = true
    },
  })
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
      timeoutMs: 2000,
    }),
    /closed before completing sign-in/,
  )
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth times out, closes the popup, and cleans up', async () => {
  const fetchImpl = async () => jsonResponse(authMethodsWithGoogle())
  const win = createFakeWindow()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
      timeoutMs: 20,
    }),
    /timed out/,
  )
  assert.equal(win.listeners.size, 0)
  assert.equal(win.popup.closed, true)
  assert.equal(win.popup.closeCalls, 1)
})

test('signInWithOAuth times out and closes the popup when auth-methods fetch stalls', async () => {
  let signal
  const fetchImpl = async (url, options = {}) => {
    signal = options.signal
    return new Promise(() => {})
  }
  const win = createFakeWindow()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
      timeoutMs: 20,
    }),
    /timed out/,
  )
  assert.ok(signal, 'discovery fetch should receive an abort signal')
  assert.equal(signal.aborted, true)
  assert.equal(win.popup.closed, true)
  assert.equal(win.popup.closeCalls, 1)
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth times out and closes the popup when auth-methods JSON stalls', async () => {
  const fetchImpl = async () => ({
    ok: true,
    status: 200,
    json: () => new Promise(() => {}),
  })
  const win = createFakeWindow()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
      timeoutMs: 20,
    }),
    /timed out/,
  )
  assert.equal(win.popup.closed, true)
  assert.equal(win.popup.closeCalls, 1)
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth rejects and cleans up when the popup closes during discovery', async () => {
  let signal
  let markStarted
  const fetchStarted = new Promise((resolve) => {
    markStarted = resolve
  })
  const fetchImpl = (url, options = {}) => {
    signal = options.signal
    markStarted()
    return new Promise(() => {})
  }
  const win = createFakeWindow()
  const pending = signInWithOAuth({
    provider: 'google',
    fetchImpl,
    windowRef: win,
    locationRef: { origin: ORIGIN },
    timeoutMs: 5000,
  })

  await fetchStarted
  const started = Date.now()
  win.popup.closed = true
  await assert.rejects(pending, /closed before completing sign-in/)
  assert.ok(Date.now() - started < 2000, 'should reject on the popup-close poll, not the timeout')
  assert.ok(signal, 'discovery fetch should receive an abort signal')
  assert.equal(signal.aborted, true)
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth closes the popup when the provider list is malformed', async () => {
  const fetchImpl = async () => jsonResponse({ oauth2: { enabled: true, providers: 'not-an-array' } })
  const win = createFakeWindow()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /not available on this server/,
  )
  assert.equal(win.popup.closed, true)
  assert.equal(win.popup.closeCalls, 1)
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth closes the popup when a provider entry is malformed', async () => {
  const fetchImpl = async () =>
    jsonResponse({ oauth2: { enabled: true, providers: [null, 'google', { name: 'google' }] } })
  const win = createFakeWindow()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /Missing OAuth authorization URL/,
  )
  assert.equal(win.popup.closed, true)
  assert.equal(win.popup.closeCalls, 1)
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth closes the popup when the auth-methods payload is malformed', async () => {
  const fetchImpl = async () => ({
    ok: true,
    status: 200,
    json: async () => 'not-an-object',
  })
  const win = createFakeWindow()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
    }),
    /not available on this server/,
  )
  assert.equal(win.popup.closed, true)
  assert.equal(win.popup.closeCalls, 1)
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth resolves when the popup closes before a queued callback message is delivered', async () => {
  const fetchImpl = async (url) => {
    if (url === '/api/collections/users/auth-methods') return jsonResponse(authMethodsWithGoogle())
    return jsonResponse({ token: 'jwt', record: { id: 'user-1' } })
  }
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      // The callback page posts its message and then closes. The popup-close
      // poll fires in that race window, before the queued message is delivered
      // to the opener. The opener must still accept the message and resolve.
      setTimeout(() => {
        w.popup.closed = true
      }, 0)
      setTimeout(() => {
        w.dispatchMessage({
          type: 'sharebridge:oauth2',
          code: 'auth-code',
          state: 'state-123',
          error: '',
        })
      }, 520)
    },
  })

  const result = await signInWithOAuth({
    provider: 'google',
    fetchImpl,
    windowRef: win,
    locationRef: { origin: ORIGIN },
    timeoutMs: 5000,
  })

  assert.equal(result.token, 'jwt')
  assert.equal(result.record.id, 'user-1')
  assert.equal(win.popup.closeCalls, 1)
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth still rejects when the popup closes before any callback message', async () => {
  const fetchImpl = async (url) => {
    if (url === '/api/collections/users/auth-methods') return jsonResponse(authMethodsWithGoogle())
    return jsonResponse({ token: 'jwt', record: { id: 'user-1' } })
  }
  const win = createFakeWindow({
    onOpen: ({ popup }) => {
      popup.closed = true
    },
  })
  const started = Date.now()
  await assert.rejects(
    signInWithOAuth({
      provider: 'google',
      fetchImpl,
      windowRef: win,
      locationRef: { origin: ORIGIN },
      timeoutMs: 5000,
    }),
    /The sign-in window was closed before completing sign-in\./,
  )
  assert.ok(Date.now() - started < 2000, 'should reject on the popup-close poll, not the timeout')
  assert.equal(win.listeners.size, 0)
})

for (const [label, state] of [
  ['missing', undefined],
  ['empty', ''],
  ['blank', '   '],
  ['non-string', 123],
  ['null', null],
]) {
  test(`signInWithOAuth rejects a provider with a ${label} state and closes the popup`, async () => {
    const fetchImpl = async () => {
      const methods = authMethodsWithGoogle()
      if (state === undefined) {
        delete methods.oauth2.providers[0].state
      } else {
        methods.oauth2.providers[0].state = state
      }
      return jsonResponse(methods)
    }
    const win = createFakeWindow()
    await assert.rejects(
      signInWithOAuth({
        provider: 'google',
        fetchImpl,
        windowRef: win,
        locationRef: { origin: ORIGIN },
      }),
      /invalid request state/,
    )
    assert.equal(win.popup.closed, true)
    assert.equal(win.popup.closeCalls, 1)
    assert.equal(win.popup.location.href, 'about:blank')
    assert.equal(win.listeners.size, 0)
  })
}

for (const [label, verifier] of [
  ['missing', undefined],
  ['null', null],
  ['empty', ''],
  ['whitespace-only', '   '],
  ['non-string', 123],
]) {
  test(`signInWithOAuth rejects a provider with a ${label} PKCE verifier and closes the popup`, async () => {
    const fetchImpl = async () => {
      const methods = authMethodsWithGoogle()
      if (verifier === undefined) {
        delete methods.oauth2.providers[0].codeVerifier
      } else {
        methods.oauth2.providers[0].codeVerifier = verifier
      }
      return jsonResponse(methods)
    }
    const win = createFakeWindow()
    await assert.rejects(
      signInWithOAuth({
        provider: 'google',
        fetchImpl,
        windowRef: win,
        locationRef: { origin: ORIGIN },
      }),
      /invalid PKCE verifier/,
    )
    assert.equal(win.popup.closed, true)
    assert.equal(win.popup.closeCalls, 1)
    assert.equal(win.popup.location.href, 'about:blank')
    assert.equal(win.listeners.size, 0)
  })
}

for (const [label, payload, pattern] of [
  ['an empty object', {}, /did not return a session token/],
  ['a missing token', { record: { id: 'user-1' } }, /did not return a session token/],
  ['an empty token', { token: '', record: { id: 'user-1' } }, /did not return a session token/],
  ['a non-string token', { token: 42, record: { id: 'user-1' } }, /did not return a session token/],
  ['a missing record', { token: 'jwt' }, /did not return an account record/],
  ['a non-object record', { token: 'jwt', record: 'user-1' }, /did not return an account record/],
  ['a missing record id', { token: 'jwt', record: {} }, /did not return an account record/],
  ['an empty record id', { token: 'jwt', record: { id: '' } }, /did not return an account record/],
]) {
  test(`signInWithOAuth rejects an auth response with ${label}`, async () => {
    const fetchImpl = async (url) => {
      if (url === '/api/collections/users/auth-methods') return jsonResponse(authMethodsWithGoogle())
      return jsonResponse(payload)
    }
    const win = validCallbackWindow()
    await assert.rejects(
      signInWithOAuth({
        provider: 'google',
        fetchImpl,
        windowRef: win,
        locationRef: { origin: ORIGIN },
      }),
      pattern,
    )
    assert.equal(win.listeners.size, 0)
  })
}

test('signInWithOAuth returns credentials for a valid auth response', async () => {
  const fetchImpl = async (url) => {
    if (url === '/api/collections/users/auth-methods') return jsonResponse(authMethodsWithGoogle())
    return jsonResponse({ token: 'jwt', record: { id: 'user-1', email: 'a@example.com' } })
  }
  const win = validCallbackWindow()
  const result = await signInWithOAuth({
    provider: 'google',
    fetchImpl,
    windowRef: win,
    locationRef: { origin: ORIGIN },
  })
  assert.deepEqual(result, { token: 'jwt', record: { id: 'user-1', email: 'a@example.com' } })
  assert.equal(win.listeners.size, 0)
})
