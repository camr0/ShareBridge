import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  buildAuthorizeURL, completeOAuthCallback, findOAuthProvider, oauthErrorMessage,
  parseOAuthCallback, startOAuthRedirect,
} from './oauth.js'

const origin = 'https://sharebridge.test'
const redirectURL = origin + '/oauth2/callback'
const provider = {
  name: 'google', state: 'state-123', codeVerifier: 'verifier-456',
  authURL: 'https://google.example/auth?state=state-123&code_challenge=abc&redirect_uri=',
}
const methods = { oauth2: { enabled: true, providers: [provider] } }
const credentials = { token: 'new-jwt', record: { id: 'user-1', email: 'a@example.com' } }

function makeStorage(initial = {}) {
  const map = new Map(Object.entries(initial))
  return {
    map,
    getItem: key => (map.has(key) ? map.get(key) : null),
    setItem: (key, value) => map.set(key, String(value)),
    removeItem: key => map.delete(key),
  }
}

function makeLocation(search = '', pathname = '/oauth2/callback') {
  const assigned = []
  return {
    origin,
    pathname,
    search,
    assigned,
    assign(url) { assigned.push(url) },
  }
}

function makeHistory() {
  const calls = []
  return {
    calls,
    replaceState(state, unused, url) { calls.push({ state, unused, url }) },
  }
}

for (const suffix of ['', '?next=/account&x=1']) {
  test('encodes the redirect URI ' + redirectURL + suffix, () => {
    assert.equal(
      buildAuthorizeURL(provider, redirectURL + suffix),
      provider.authURL + encodeURIComponent(redirectURL + suffix),
    )
  })
}

test('missing authorization URL', () => {
  assert.throws(() => buildAuthorizeURL({}, redirectURL), /Missing OAuth authorization URL/)
})

test('callback query parsing', () => {
  const empty = { code: '', state: '', error: '', errorDescription: '' }
  assert.deepEqual(parseOAuthCallback(''), empty)
  assert.deepEqual(parseOAuthCallback('?code=c&state=s'), { ...empty, code: 'c', state: 's' })
  assert.deepEqual(
    parseOAuthCallback('?error=denied&error_description=No%20thanks'),
    { ...empty, error: 'denied', errorDescription: 'No thanks' },
  )
})

test('only configured providers are available', () => {
  assert.equal(findOAuthProvider(methods, 'google'), provider)
  assert.equal(findOAuthProvider(methods, 'github'), null)
  assert.equal(findOAuthProvider({ oauth2: { enabled: false, providers: [provider] } }, 'google'), null)
  assert.equal(findOAuthProvider(null, 'google'), null)
})

test('uses the server message or a fallback', () => {
  assert.equal(oauthErrorMessage({ message: 'Denied' }), 'Denied')
  for (const data of [{}, null]) assert.equal(oauthErrorMessage(data, 'Fallback'), 'Fallback')
})

test('startOAuthRedirect stores transaction and redirects in same tab for sign-in', async () => {
  const storage = makeStorage()
  const loc = makeLocation()
  const requests = []
  const fetchImpl = async url => {
    requests.push(url)
    return Response.json(methods)
  }

  await startOAuthRedirect({
    provider: 'google',
    purpose: 'signin',
    returnTo: '/i/abc#pass',
    fallbackPath: '/login?share=1',
    fetchImpl,
    locationRef: loc,
    storage,
    now: () => 1000,
  })

  assert.deepEqual(requests, ['/api/collections/users/auth-methods'])
  assert.deepEqual(loc.assigned, [provider.authURL + encodeURIComponent(redirectURL)])
  const tx = JSON.parse(storage.getItem('sharebridge.oauth2'))
  assert.deepEqual(tx, {
    provider: 'google',
    state: 'state-123',
    codeVerifier: 'verifier-456',
    redirectURL,
    purpose: 'signin',
    returnTo: '/i/abc#pass',
    fallbackPath: '/login?share=1',
    userId: '',
    createdAt: 1000,
  })
})

test('startOAuthRedirect validates purpose and userId for link', async () => {
  const storage = makeStorage()
  const loc = makeLocation()
  const fetchImpl = async () => { throw new Error('should not fetch') }

  await assert.rejects(
    startOAuthRedirect({ provider: 'google', purpose: 'other', fetchImpl, locationRef: loc, storage }),
    /Invalid sign-in request/,
  )
  await assert.rejects(
    startOAuthRedirect({ provider: 'google', purpose: 'link', userId: '   ', fetchImpl, locationRef: loc, storage }),
    /Account unavailable/,
  )
  assert.equal(loc.assigned.length, 0)
  assert.equal(storage.getItem('sharebridge.oauth2'), null)
})

for (const unsafe of ['//evil.example', 'https://evil.example/x', '/\\evil.example', 'javascript:alert(1)', '']) {
  test('startOAuthRedirect sanitizes unsafe returnTo and fallbackPath: ' + JSON.stringify(unsafe), async () => {
    const storage = makeStorage()
    const loc = makeLocation()
    await startOAuthRedirect({
      provider: 'google',
      purpose: 'signin',
      returnTo: unsafe,
      fallbackPath: unsafe,
      fetchImpl: async () => Response.json(methods),
      locationRef: loc,
      storage,
      now: () => 1000,
    })
    const tx = JSON.parse(storage.getItem('sharebridge.oauth2'))
    assert.equal(tx.returnTo, '/account')
    assert.equal(tx.fallbackPath, '/login')
  })
}

for (const [label, discover, pattern] of [
  ['network failure', () => Promise.reject(new Error('offline')), /Check your connection/],
  ['server error', () => new Response(null, { status: 500 }), /Unable to load sign-in methods/],
  ['disabled', () => Response.json({ oauth2: { enabled: false } }), /not available/],
  ['bad provider list', () => Response.json({ oauth2: { providers: 'bad' } }), /not available/],
  ['bad entry', () => Response.json({ oauth2: { providers: [null, 'google', { name: 'google' }] } }), /Missing OAuth/],
  ['bad payload', () => Response.json('not-an-object'), /not available/],
]) {
  test('startOAuthRedirect discovery rejects ' + label + ' before navigating', async () => {
    const storage = makeStorage()
    const loc = makeLocation()
    await assert.rejects(
      startOAuthRedirect({ provider: 'google', fetchImpl: discover, locationRef: loc, storage }),
      pattern,
    )
    assert.equal(loc.assigned.length, 0)
    assert.equal(storage.getItem('sharebridge.oauth2'), null)
  })
}

for (const [field, pattern] of [['state', /invalid request state/], ['codeVerifier', /invalid PKCE verifier/]]) {
  for (const value of [undefined, null, '', '   ', 123]) {
    test('startOAuthRedirect rejects ' + field + ' = ' + JSON.stringify(value) + ' before navigating', async () => {
      const storage = makeStorage()
      const loc = makeLocation()
      const fetchImpl = async () => Response.json({ oauth2: { providers: [{ ...provider, [field]: value }] } })
      await assert.rejects(
        startOAuthRedirect({ provider: 'google', fetchImpl, locationRef: loc, storage }),
        pattern,
      )
      assert.equal(loc.assigned.length, 0)
      assert.equal(storage.getItem('sharebridge.oauth2'), null)
    })
  }
}

test('startOAuthRedirect fails before navigating when sessionStorage is unavailable', async () => {
  const loc = makeLocation()
  const fetchImpl = async () => Response.json(methods)

  await assert.rejects(
    startOAuthRedirect({ provider: 'google', fetchImpl, locationRef: loc, storage: null }),
    /session storage is unavailable/,
  )
  await assert.rejects(
    startOAuthRedirect({
      provider: 'google',
      fetchImpl,
      locationRef: loc,
      storage: { setItem() { throw new Error('quota exceeded') } },
    }),
    /session storage is unavailable/,
  )
  assert.equal(loc.assigned.length, 0)
})

test('completeOAuthCallback sign-in happy path exchanges without Authorization, strips query, and clears share return', async () => {
  const storage = makeStorage({ 'sharebridge.returnTo': '/i/abc#pw' })
  const local = makeStorage()
  const loc = makeLocation()
  await startOAuthRedirect({
    provider: 'google',
    purpose: 'signin',
    returnTo: '/i/abc#pw',
    fallbackPath: '/login?share=1',
    fetchImpl: async () => Response.json(methods),
    locationRef: loc,
    storage,
    now: () => 5000,
  })

  const requests = []
  const hist = makeHistory()
  const result = await completeOAuthCallback({
    fetchImpl: async (url, options) => {
      requests.push({ url, ...options })
      return Response.json(credentials)
    },
    locationRef: makeLocation('?code=auth-code&state=state-123'),
    historyRef: hist,
    storage,
    localStorageRef: local,
    now: () => 6000,
  })

  assert.deepEqual(result, {
    ok: true,
    returnTo: '/i/abc#pw',
    token: 'new-jwt',
    record: credentials.record,
  })
  assert.deepEqual(hist.calls, [{ state: null, unused: '', url: '/oauth2/callback' }])
  assert.equal(storage.getItem('sharebridge.oauth2'), null)
  assert.equal(storage.getItem('sharebridge.returnTo'), null)
  assert.equal(local.getItem('pb_token'), 'new-jwt')
  assert.equal(requests.length, 1)
  assert.equal(requests[0].url, '/api/collections/users/auth-with-oauth2')
  assert.equal(requests[0].headers.Authorization, undefined)
  assert.equal(requests[0].headers['X-ShareBridge-Link-User'], undefined)
  assert.deepEqual(JSON.parse(requests[0].body), {
    provider: 'google',
    code: 'auth-code',
    codeVerifier: 'verifier-456',
    redirectURL,
  })
})

test('completeOAuthCallback link happy path sends Authorization and verifies userId', async () => {
  const storage = makeStorage({ 'sharebridge.returnTo': '/s/keepme' })
  const local = makeStorage({ pb_token: 'existing-jwt' })
  await startOAuthRedirect({
    provider: 'google',
    purpose: 'link',
    userId: 'user-1',
    returnTo: '/account',
    fallbackPath: '/account',
    fetchImpl: async () => Response.json(methods),
    locationRef: makeLocation(),
    storage,
    now: () => 1000,
  })

  const requests = []
  const result = await completeOAuthCallback({
    fetchImpl: async (url, options) => {
      requests.push({ url, ...options })
      return Response.json(credentials)
    },
    locationRef: makeLocation('?code=auth-code&state=state-123'),
    historyRef: makeHistory(),
    storage,
    localStorageRef: local,
    now: () => 2000,
  })

  assert.equal(result.ok, true)
  assert.equal(result.returnTo, '/account')
  assert.equal(requests[0].headers.Authorization, 'Bearer existing-jwt')
  assert.equal(requests[0].headers['X-ShareBridge-Link-User'], 'user-1')
  assert.equal(local.getItem('pb_token'), 'new-jwt')
  assert.equal(storage.getItem('sharebridge.returnTo'), '/s/keepme')
})

test('completeOAuthCallback link fails without overwriting pb_token when token is missing or record id mismatches', async () => {
  const baseTx = {
    provider: 'google',
    state: 'state-123',
    codeVerifier: 'verifier-456',
    redirectURL,
    purpose: 'link',
    returnTo: '/account',
    fallbackPath: '/account',
    userId: 'user-1',
    createdAt: 1000,
  }

  let fetchCalls = 0
  const missingToken = await completeOAuthCallback({
    fetchImpl: async () => { fetchCalls++; return Response.json(credentials) },
    locationRef: makeLocation('?code=c&state=state-123'),
    historyRef: makeHistory(),
    storage: makeStorage({ 'sharebridge.oauth2': JSON.stringify(baseTx) }),
    localStorageRef: makeStorage(),
    now: () => 2000,
  })
  assert.equal(missingToken.ok, false)
  assert.equal(missingToken.fallbackPath, '/login')
  assert.match(missingToken.message, /session expired/i)
  assert.equal(fetchCalls, 0)

  const local = makeStorage({ pb_token: 'original-jwt' })
  const mismatch = await completeOAuthCallback({
    fetchImpl: async () => Response.json({ token: 'other-jwt', record: { id: 'user-2' } }),
    locationRef: makeLocation('?code=c&state=state-123'),
    historyRef: makeHistory(),
    storage: makeStorage({ 'sharebridge.oauth2': JSON.stringify(baseTx) }),
    localStorageRef: local,
    now: () => 2000,
  })
  assert.equal(mismatch.ok, false)
  assert.equal(mismatch.fallbackPath, '/account')
  assert.match(mismatch.message, /another ShareBridge account/)
  assert.equal(local.getItem('pb_token'), 'original-jwt')
})

test('completeOAuthCallback rejects state mismatch, provider error, and missing code without exchanging', async () => {
  const baseTx = {
    provider: 'google',
    state: 'state-123',
    codeVerifier: 'verifier-456',
    redirectURL,
    purpose: 'signin',
    returnTo: '/account',
    fallbackPath: '/register',
    userId: '',
    createdAt: 1000,
  }

  for (const [search, pattern] of [
    ['?code=c&state=wrong', /did not match/],
    ['?error=access_denied&error_description=User%20cancelled&state=state-123', /User cancelled/],
    ['?error=access_denied&state=state-123', /Sign-in failed: access_denied/],
    ['?state=state-123', /authorization code/],
  ]) {
    let fetchCalls = 0
    const hist = makeHistory()
    const storage = makeStorage({ 'sharebridge.oauth2': JSON.stringify(baseTx) })
    const result = await completeOAuthCallback({
      fetchImpl: async () => { fetchCalls++; return Response.json(credentials) },
      locationRef: makeLocation(search),
      historyRef: hist,
      storage,
      localStorageRef: makeStorage(),
      now: () => 2000,
    })
    assert.equal(result.ok, false)
    assert.match(result.message, pattern)
    assert.equal(result.fallbackPath, '/register')
    assert.equal(fetchCalls, 0)
    assert.equal(storage.getItem('sharebridge.oauth2'), null)
    assert.equal(hist.calls.length, 1)
  }
})

test('completeOAuthCallback rejects missing, malformed, expired, and replayed transactions', async () => {
  const tx = {
    provider: 'google',
    state: 'state-123',
    codeVerifier: 'verifier-456',
    redirectURL,
    purpose: 'signin',
    returnTo: '/account',
    fallbackPath: '/login',
    userId: '',
    createdAt: 100_000,
  }

  const missing = await completeOAuthCallback({
    fetchImpl: async () => Response.json(credentials),
    locationRef: makeLocation('?code=c&state=state-123'),
    historyRef: makeHistory(),
    storage: makeStorage(),
    localStorageRef: makeStorage(),
    now: () => 100_500,
  })
  assert.equal(missing.ok, false)
  assert.equal(missing.fallbackPath, '/login')

  const malformed = await completeOAuthCallback({
    fetchImpl: async () => Response.json(credentials),
    locationRef: makeLocation('?code=c&state=state-123'),
    historyRef: makeHistory(),
    storage: makeStorage({ 'sharebridge.oauth2': '{not-json' }),
    localStorageRef: makeStorage(),
    now: () => 100_500,
  })
  assert.equal(malformed.ok, false)

  for (const nowMs of [100_000 + 10 * 60 * 1000 + 1, 100_000 - 60_001]) {
    const expired = await completeOAuthCallback({
      fetchImpl: async () => Response.json(credentials),
      locationRef: makeLocation('?code=c&state=state-123'),
      historyRef: makeHistory(),
      storage: makeStorage({ 'sharebridge.oauth2': JSON.stringify(tx) }),
      localStorageRef: makeStorage(),
      now: () => nowMs,
    })
    assert.equal(expired.ok, false)
    assert.match(expired.message, /expired/i)
  }

  // Single-use replay protection
  const replayStorage = makeStorage({ 'sharebridge.oauth2': JSON.stringify(tx) })
  const first = await completeOAuthCallback({
    fetchImpl: async () => Response.json(credentials),
    locationRef: makeLocation('?code=c&state=state-123'),
    historyRef: makeHistory(),
    storage: replayStorage,
    localStorageRef: makeStorage(),
    now: () => 100_500,
  })
  assert.equal(first.ok, true)
  const second = await completeOAuthCallback({
    fetchImpl: async () => Response.json(credentials),
    locationRef: makeLocation('?code=c&state=state-123'),
    historyRef: makeHistory(),
    storage: replayStorage,
    localStorageRef: makeStorage(),
    now: () => 100_600,
  })
  assert.equal(second.ok, false)
  assert.match(second.message, /expired or was already used/i)
})

test('completeOAuthCallback sanitizes tampered returnTo and fallbackPath from storage', async () => {
  const tx = {
    provider: 'google',
    state: 'state-123',
    codeVerifier: 'verifier-456',
    redirectURL,
    purpose: 'signin',
    returnTo: '//evil.example/steal',
    fallbackPath: 'https://evil.example/phish',
    userId: '',
    createdAt: 1000,
  }
  const okRes = await completeOAuthCallback({
    fetchImpl: async () => Response.json(credentials),
    locationRef: makeLocation('?code=c&state=state-123'),
    historyRef: makeHistory(),
    storage: makeStorage({ 'sharebridge.oauth2': JSON.stringify(tx) }),
    localStorageRef: makeStorage(),
    now: () => 2000,
  })
  assert.equal(okRes.ok, true)
  assert.equal(okRes.returnTo, '/account')

  const errRes = await completeOAuthCallback({
    fetchImpl: async () => Response.json({ message: 'Conflict' }, { status: 409 }),
    locationRef: makeLocation('?code=c&state=state-123'),
    historyRef: makeHistory(),
    storage: makeStorage({ 'sharebridge.oauth2': JSON.stringify(tx) }),
    localStorageRef: makeStorage(),
    now: () => 2000,
  })
  assert.equal(errRes.ok, false)
  assert.equal(errRes.fallbackPath, '/login')
  assert.equal(errRes.message, 'Conflict')
})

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
  test('completeOAuthCallback exchange rejects ' + label, async () => {
    const tx = {
      provider: 'google',
      state: 'state-123',
      codeVerifier: 'verifier-456',
      redirectURL,
      purpose: 'signin',
      returnTo: '/account',
      fallbackPath: '/login',
      userId: '',
      createdAt: 1000,
    }
    const result = await completeOAuthCallback({
      fetchImpl: async () => Response.json(payload),
      locationRef: makeLocation('?code=c&state=state-123'),
      historyRef: makeHistory(),
      storage: makeStorage({ 'sharebridge.oauth2': JSON.stringify(tx) }),
      localStorageRef: makeStorage(),
      now: () => 2000,
    })
    assert.equal(result.ok, false)
    assert.match(result.message, pattern)
  })
}

test('throwing global storage getters still strip callback query and return structured errors', async t => {
  const prevSessionDesc = Object.getOwnPropertyDescriptor(globalThis, 'sessionStorage')
  const prevLocalDesc = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
  t.after(() => {
    if (prevSessionDesc) Object.defineProperty(globalThis, 'sessionStorage', prevSessionDesc)
    else delete globalThis.sessionStorage
    if (prevLocalDesc) Object.defineProperty(globalThis, 'localStorage', prevLocalDesc)
    else delete globalThis.localStorage
  })

  const securityError = () => { throw new Error('SecurityError: storage blocked') }
  Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, get: securityError })
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, get: securityError })

  const loc = makeLocation()
  await assert.rejects(
    startOAuthRedirect({
      provider: 'google',
      fetchImpl: async () => Response.json(methods),
      locationRef: loc,
    }),
    /session storage is unavailable/,
  )
  assert.equal(loc.assigned.length, 0)

  const hist = makeHistory()
  const result = await completeOAuthCallback({
    fetchImpl: async () => Response.json(credentials),
    locationRef: makeLocation('?code=secret-code&state=secret-state'),
    historyRef: hist,
  })
  assert.equal(result.ok, false)
  assert.match(result.message, /session storage is unavailable/)
  assert.equal(result.fallbackPath, '/login')
  assert.deepEqual(hist.calls, [{ state: null, unused: '', url: '/oauth2/callback' }])
})

test('startOAuthRedirect and completeOAuthCallback enforce bounded request timeouts', async () => {
  const stall = () => new Promise(() => {})
  let discoverySignal
  await assert.rejects(
    startOAuthRedirect({
      provider: 'google',
      fetchImpl: (_url, opts) => {
        discoverySignal = opts.signal
        return stall()
      },
      locationRef: makeLocation(),
      storage: makeStorage(),
      timeoutMs: 20,
    }),
    /timed out/,
  )
  assert.equal(discoverySignal.aborted, true)

  const tx = {
    provider: 'google',
    state: 'state-123',
    codeVerifier: 'verifier-456',
    redirectURL,
    purpose: 'signin',
    returnTo: '/account',
    fallbackPath: '/login',
    userId: '',
    createdAt: 1000,
  }
  let exchangeSignal
  const res = await completeOAuthCallback({
    fetchImpl: (_url, opts) => {
      exchangeSignal = opts.signal
      return stall()
    },
    locationRef: makeLocation('?code=c&state=state-123'),
    historyRef: makeHistory(),
    storage: makeStorage({ 'sharebridge.oauth2': JSON.stringify(tx) }),
    localStorageRef: makeStorage(),
    now: () => 2000,
    timeoutMs: 20,
  })
  assert.equal(res.ok, false)
  assert.match(res.message, /timed out/)
  assert.equal(exchangeSignal.aborted, true)
})
