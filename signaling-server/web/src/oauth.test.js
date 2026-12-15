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
      queueMicrotask(() => {
        w.dispatchMessage({ type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' })
      })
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
  assert.equal(
    win.lastOpen.url,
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
      queueMicrotask(() => {
        w.dispatchMessage({ type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' })
      })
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

test('signInWithOAuth rejects when the provider is not configured', async () => {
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
  assert.equal(win.lastOpen, null)
})

test('signInWithOAuth rejects when the popup is blocked', async () => {
  const fetchImpl = async () => jsonResponse(authMethodsWithGoogle())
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
})

test('signInWithOAuth rejects a callback whose state does not match', async () => {
  const fetchImpl = async () => jsonResponse(authMethodsWithGoogle())
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      queueMicrotask(() => {
        w.dispatchMessage({ type: 'sharebridge:oauth2', code: 'auth-code', state: 'wrong-state', error: '' })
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
    /did not match/,
  )
  assert.equal(win.listeners.size, 0)
})

test('signInWithOAuth surfaces provider errors from the callback', async () => {
  const fetchImpl = async () => jsonResponse(authMethodsWithGoogle())
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      queueMicrotask(() => {
        w.dispatchMessage({
          type: 'sharebridge:oauth2',
          code: '',
          state: 'state-123',
          error: 'access_denied',
          errorDescription: 'User denied access',
        })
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
      { message: 'this sign-in account is already linked to another ShareBridge account' },
      { ok: false, status: 400 },
    )
  }
  const win = createFakeWindow({
    onOpen: ({ win: w }) => {
      queueMicrotask(() => {
        w.dispatchMessage({ type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' })
      })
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
      queueMicrotask(() => {
        w.dispatchMessage({ type: 'sharebridge:oauth2', code: 'evil', state: 'state-123' }, 'https://evil.test')
        w.dispatchMessage({ type: 'sharebridge:oauth2', code: 'auth-code', state: 'state-123', error: '' }, ORIGIN)
      })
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
