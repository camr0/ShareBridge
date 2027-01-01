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

const makeStorage = (initial = {}) => {
  const map = new Map(Object.entries(initial))
  return {
    map,
    getItem: key => (map.has(key) ? map.get(key) : null),
    setItem: (key, value) => map.set(key, String(value)),
    removeItem: key => map.delete(key),
  }
}

const makeLocation = (search = '', pathname = '/oauth2/callback') => {
  const assigned = []
  return { origin, pathname, search, assigned, assign(url) { assigned.push(url) } }
}

const makeHistory = () => {
  const calls = []
  return { calls, replaceState(state, unused, url) { calls.push({ state, unused, url }) } }
}

const makeTx = (overrides = {}) => ({
  provider: 'google', state: 'state-123', codeVerifier: 'verifier-456', redirectURL,
  purpose: 'signin', returnTo: '/account', fallbackPath: '/login', userId: '', createdAt: 1000,
  ...overrides,
})

function runCallback({
  tx = makeTx(), search = '?code=auth-code&state=state-123',
  fetchImpl = async () => Response.json(credentials),
  storage = tx === null ? makeStorage() : makeStorage({ 'sharebridge.oauth2': typeof tx === 'string' ? tx : JSON.stringify(tx) }),
  localStorageRef = makeStorage(), now = () => 2000, timeoutMs,
} = {}) {
  const historyRef = makeHistory()
  const locationRef = makeLocation(search)
  const promise = completeOAuthCallback({ fetchImpl, locationRef, historyRef, storage, localStorageRef, now, timeoutMs })
  return { promise, historyRef, storage, localStorageRef }
}

for (const suffix of ['', '?next=/account&x=1']) {
  test('encodes the redirect URI ' + redirectURL + suffix, () => {
    assert.equal(buildAuthorizeURL(provider, redirectURL + suffix), provider.authURL + encodeURIComponent(redirectURL + suffix))
  })
}

test('missing authorization URL', () => {
  assert.throws(() => buildAuthorizeURL({}, redirectURL), /Missing OAuth authorization URL/)
})

test('callback query parsing', () => {
  const empty = { code: '', state: '', error: '', errorDescription: '' }
  assert.deepEqual(parseOAuthCallback(''), empty)
  assert.deepEqual(parseOAuthCallback('?code=c&state=s'), { ...empty, code: 'c', state: 's' })
  assert.deepEqual(parseOAuthCallback('?error=denied&error_description=No%20thanks'),
    { ...empty, error: 'denied', errorDescription: 'No thanks' })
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
  const storage = makeStorage(), loc = makeLocation(), requests = []
  await startOAuthRedirect({
    provider: 'google', purpose: 'signin', returnTo: '/i/abc#pass', fallbackPath: '/login?share=1',
    fetchImpl: async url => { requests.push(url); return Response.json(methods) },
    locationRef: loc, storage, now: () => 1000,
  })
  assert.deepEqual(requests, ['/api/collections/users/auth-methods'])
  assert.deepEqual(loc.assigned, [provider.authURL + encodeURIComponent(redirectURL)])
  assert.deepEqual(JSON.parse(storage.getItem('sharebridge.oauth2')), makeTx({ returnTo: '/i/abc#pass', fallbackPath: '/login?share=1' }))
})

test('startOAuthRedirect validates purpose and userId for link', async () => {
  const storage = makeStorage(), loc = makeLocation()
  const fetchImpl = async () => { throw new Error('should not fetch') }
  await assert.rejects(startOAuthRedirect({ provider: 'google', purpose: 'other', fetchImpl, locationRef: loc, storage }), /Invalid sign-in request/)
  await assert.rejects(startOAuthRedirect({ provider: 'google', purpose: 'link', userId: '   ', fetchImpl, locationRef: loc, storage }), /Account unavailable/)
  assert.equal(loc.assigned.length, 0)
  assert.equal(storage.getItem('sharebridge.oauth2'), null)
})

for (const unsafe of ['//evil.example', 'https://evil.example/x', '/\\evil.example', 'javascript:alert(1)', '']) {
  test('startOAuthRedirect sanitizes unsafe paths: ' + JSON.stringify(unsafe), async () => {
    const storage = makeStorage(), loc = makeLocation()
    await startOAuthRedirect({
      provider: 'google', returnTo: unsafe, fallbackPath: unsafe,
      fetchImpl: async () => Response.json(methods), locationRef: loc, storage, now: () => 1000,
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
    const storage = makeStorage(), loc = makeLocation()
    await assert.rejects(startOAuthRedirect({ provider: 'google', fetchImpl: discover, locationRef: loc, storage }), pattern)
    assert.equal(loc.assigned.length, 0)
    assert.equal(storage.getItem('sharebridge.oauth2'), null)
  })
}

for (const [field, pattern] of [['state', /invalid request state/], ['codeVerifier', /invalid PKCE verifier/]]) {
  for (const value of [undefined, null, '', '   ', 123]) {
    test('startOAuthRedirect rejects ' + field + ' = ' + JSON.stringify(value), async () => {
      const storage = makeStorage(), loc = makeLocation()
      const fetchImpl = async () => Response.json({ oauth2: { providers: [{ ...provider, [field]: value }] } })
      await assert.rejects(startOAuthRedirect({ provider: 'google', fetchImpl, locationRef: loc, storage }), pattern)
      assert.equal(loc.assigned.length, 0)
    })
  }
}

test('startOAuthRedirect fails before navigating when sessionStorage is unavailable', async () => {
  const loc = makeLocation(), fetchImpl = async () => Response.json(methods)
  for (const storage of [null, { setItem() { throw new Error('quota') } }]) {
    await assert.rejects(startOAuthRedirect({ provider: 'google', fetchImpl, locationRef: loc, storage }), /session storage is unavailable/)
  }
  assert.equal(loc.assigned.length, 0)
})

test('completeOAuthCallback sign-in happy path exchanges without Authorization, strips query, and clears share return', async () => {
  const storage = makeStorage({ 'sharebridge.returnTo': '/i/abc#pw' }), local = makeStorage()
  await startOAuthRedirect({
    provider: 'google', purpose: 'signin', returnTo: '/i/abc#pw', fallbackPath: '/login?share=1',
    fetchImpl: async () => Response.json(methods), locationRef: makeLocation(), storage, now: () => 5000,
  })
  const requests = []
  const { promise, historyRef } = runCallback({
    storage, localStorageRef: local, now: () => 6000,
    fetchImpl: async (url, opts) => { requests.push({ url, ...opts }); return Response.json(credentials) },
  })
  assert.deepEqual(await promise, { ok: true, returnTo: '/i/abc#pw', token: 'new-jwt', record: credentials.record })
  assert.deepEqual(historyRef.calls, [{ state: null, unused: '', url: '/oauth2/callback' }])
  assert.equal(storage.getItem('sharebridge.oauth2'), null)
  assert.equal(storage.getItem('sharebridge.returnTo'), null)
  assert.equal(local.getItem('pb_token'), 'new-jwt')
  assert.equal(requests[0].headers.Authorization, undefined)
  assert.equal(requests[0].headers['X-ShareBridge-Link-User'], undefined)
  assert.deepEqual(JSON.parse(requests[0].body), { provider: 'google', code: 'auth-code', codeVerifier: 'verifier-456', redirectURL })
})

test('completeOAuthCallback link happy path sends Authorization and X-ShareBridge-Link-User', async () => {
  const storage = makeStorage({ 'sharebridge.returnTo': '/s/keepme' }), local = makeStorage({ pb_token: 'existing-jwt' })
  await startOAuthRedirect({
    provider: 'google', purpose: 'link', userId: 'user-1', returnTo: '/account', fallbackPath: '/account',
    fetchImpl: async () => Response.json(methods), locationRef: makeLocation(), storage, now: () => 1000,
  })
  const requests = []
  const res = await runCallback({
    storage, localStorageRef: local,
    fetchImpl: async (url, opts) => { requests.push({ url, ...opts }); return Response.json(credentials) },
  }).promise
  assert.equal(res.ok, true)
  assert.equal(res.returnTo, '/account')
  assert.equal(requests[0].headers.Authorization, 'Bearer existing-jwt')
  assert.equal(requests[0].headers['X-ShareBridge-Link-User'], 'user-1')
  assert.equal(local.getItem('pb_token'), 'new-jwt')
  assert.equal(storage.getItem('sharebridge.returnTo'), '/s/keepme')
})

test('completeOAuthCallback link fails without overwriting pb_token when token is missing or record id mismatches', async () => {
  const linkTx = makeTx({ purpose: 'link', userId: 'user-1', fallbackPath: '/account' })
  let fetchCalls = 0
  const missing = await runCallback({ tx: linkTx, fetchImpl: async () => { fetchCalls++; return Response.json(credentials) } }).promise
  assert.equal(missing.ok, false)
  assert.equal(missing.fallbackPath, '/login')
  assert.match(missing.message, /session expired/i)
  assert.equal(fetchCalls, 0)

  const local = makeStorage({ pb_token: 'original-jwt' })
  const mismatch = await runCallback({
    tx: linkTx, localStorageRef: local,
    fetchImpl: async () => Response.json({ token: 'other-jwt', record: { id: 'user-2' } }),
  }).promise
  assert.equal(mismatch.ok, false)
  assert.equal(mismatch.fallbackPath, '/account')
  assert.match(mismatch.message, /another ShareBridge account/)
  assert.equal(local.getItem('pb_token'), 'original-jwt')
})

test('completeOAuthCallback link preserves logout or account switch during in-flight exchange', async () => {
  const linkTx = makeTx({ purpose: 'link', userId: 'user-1', fallbackPath: '/account' })

  const loggedOutStore = makeStorage({ pb_token: 'account-a-jwt' })
  const loggedOut = await runCallback({
    tx: linkTx, localStorageRef: loggedOutStore,
    fetchImpl: async () => {
      loggedOutStore.removeItem('pb_token')
      return Response.json(credentials)
    },
  }).promise
  assert.equal(loggedOut.ok, false)
  assert.equal(loggedOut.fallbackPath, '/login')
  assert.match(loggedOut.message, /session changed/i)
  assert.equal(loggedOutStore.getItem('pb_token'), null)

  const switchedStore = makeStorage({ pb_token: 'account-a-jwt' })
  const switched = await runCallback({
    tx: linkTx, localStorageRef: switchedStore,
    fetchImpl: async () => {
      switchedStore.setItem('pb_token', 'account-b-jwt')
      return Response.json(credentials)
    },
  }).promise
  assert.equal(switched.ok, false)
  assert.equal(switched.fallbackPath, '/account')
  assert.match(switched.message, /session changed/i)
  assert.equal(switchedStore.getItem('pb_token'), 'account-b-jwt')
})

test('completeOAuthCallback rejects state mismatch, provider error, and missing code without exchanging', async () => {
  for (const [search, pattern] of [
    ['?code=c&state=wrong', /did not match/],
    ['?error=access_denied&error_description=User%20cancelled&state=state-123', /User cancelled/],
    ['?error=access_denied&state=state-123', /Sign-in failed: access_denied/],
    ['?state=state-123', /authorization code/],
  ]) {
    let fetchCalls = 0
    const { promise, historyRef, storage } = runCallback({
      tx: makeTx({ fallbackPath: '/register' }), search,
      fetchImpl: async () => { fetchCalls++; return Response.json(credentials) },
    })
    const res = await promise
    assert.equal(res.ok, false)
    assert.match(res.message, pattern)
    assert.equal(res.fallbackPath, '/register')
    assert.equal(fetchCalls, 0)
    assert.equal(storage.getItem('sharebridge.oauth2'), null)
    assert.equal(historyRef.calls.length, 1)
  }
})

test('completeOAuthCallback rejects missing, malformed, expired, and replayed transactions', async () => {
  assert.equal((await runCallback({ tx: null }).promise).ok, false)
  assert.equal((await runCallback({ tx: '{not-json' }).promise).ok, false)

  const tx = makeTx({ createdAt: 100_000 })
  for (const nowMs of [100_000 + 10 * 60 * 1000 + 1, 100_000 - 60_001]) {
    const expired = await runCallback({ tx, now: () => nowMs }).promise
    assert.equal(expired.ok, false)
    assert.match(expired.message, /expired/i)
  }

  const replayStorage = makeStorage({ 'sharebridge.oauth2': JSON.stringify(tx) })
  assert.equal((await runCallback({ storage: replayStorage, now: () => 100_500 }).promise).ok, true)
  const second = await runCallback({ storage: replayStorage, now: () => 100_600 }).promise
  assert.equal(second.ok, false)
  assert.match(second.message, /expired or was already used/i)
})

test('completeOAuthCallback sanitizes tampered returnTo and fallbackPath from storage', async () => {
  const tx = makeTx({ returnTo: '//evil.example/steal', fallbackPath: 'https://evil.example/phish' })
  const okRes = await runCallback({ tx }).promise
  assert.equal(okRes.ok, true)
  assert.equal(okRes.returnTo, '/account')

  const errRes = await runCallback({ tx, fetchImpl: async () => Response.json({ message: 'Conflict' }, { status: 409 }) }).promise
  assert.equal(errRes.ok, false)
  assert.equal(errRes.fallbackPath, '/login')
  assert.equal(errRes.message, 'Conflict')
})

for (const [label, payload, pattern] of [
  ['empty object', {}, /did not return a session token/],
  ['missing token', { record: { id: 'user-1' } }, /did not return a session token/],
  ['empty token', { token: '', record: { id: 'user-1' } }, /did not return a session token/],
  ['non-string token', { token: 42, record: { id: 'user-1' } }, /did not return a session token/],
  ['missing record', { token: 'jwt' }, /did not return an account record/],
  ['non-object record', { token: 'jwt', record: 'user-1' }, /did not return an account record/],
  ['missing record id', { token: 'jwt', record: {} }, /did not return an account record/],
  ['empty record id', { token: 'jwt', record: { id: '' } }, /did not return an account record/],
]) {
  test('completeOAuthCallback exchange rejects ' + label, async () => {
    const res = await runCallback({ fetchImpl: async () => Response.json(payload) }).promise
    assert.equal(res.ok, false)
    assert.match(res.message, pattern)
  })
}

test('throwing global storage getters still strip callback query and return structured errors', async t => {
  const saved = ['sessionStorage', 'localStorage'].map(k => [k, Object.getOwnPropertyDescriptor(globalThis, k)])
  t.after(() => {
    for (const [k, desc] of saved) {
      if (desc) Object.defineProperty(globalThis, k, desc)
      else delete globalThis[k]
    }
  })
  const blocked = { configurable: true, get() { throw new Error('SecurityError') } }
  Object.defineProperty(globalThis, 'sessionStorage', blocked)
  Object.defineProperty(globalThis, 'localStorage', blocked)

  const loc = makeLocation()
  await assert.rejects(
    startOAuthRedirect({ provider: 'google', fetchImpl: async () => Response.json(methods), locationRef: loc }),
    /session storage is unavailable/,
  )
  assert.equal(loc.assigned.length, 0)

  const hist = makeHistory()
  const res = await completeOAuthCallback({
    fetchImpl: async () => Response.json(credentials),
    locationRef: makeLocation('?code=secret-code&state=secret-state'),
    historyRef: hist,
  })
  assert.equal(res.ok, false)
  assert.match(res.message, /session storage is unavailable/)
  assert.deepEqual(hist.calls, [{ state: null, unused: '', url: '/oauth2/callback' }])
})

test('startOAuthRedirect and completeOAuthCallback enforce bounded request timeouts', async () => {
  const stall = () => new Promise(() => {})
  let discoverySignal, exchangeSignal
  await assert.rejects(
    startOAuthRedirect({
      provider: 'google', fetchImpl: (_u, o) => { discoverySignal = o.signal; return stall() },
      locationRef: makeLocation(), storage: makeStorage(), timeoutMs: 20,
    }),
    /timed out/,
  )
  assert.equal(discoverySignal.aborted, true)

  const res = await runCallback({
    fetchImpl: (_u, o) => { exchangeSignal = o.signal; return stall() }, timeoutMs: 20,
  }).promise
  assert.equal(res.ok, false)
  assert.match(res.message, /timed out/)
  assert.equal(exchangeSignal.aborted, true)
})
