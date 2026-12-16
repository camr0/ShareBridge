import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  buildAuthorizeURL, findOAuthProvider, oauthErrorMessage, parseOAuthCallback,
  relayOAuthCallback, signInWithOAuth,
} from './oauth.js'

const origin = 'https://sharebridge.test'
const redirectURL = origin + '/oauth2/callback'
const provider = {
  name: 'google', state: 'state', codeVerifier: 'verifier',
  authURL: 'https://google.example/auth?state=state&code_challenge=abc&redirect_uri=',
}
const methods = { oauth2: { enabled: true, providers: [provider] } }
const credentials = { token: 'jwt', record: { id: 'user-1', email: 'a@example.com' } }
const callback = { type: 'sharebridge:oauth2', state: 'state', code: 'code' }
const stall = () => new Promise(() => {})

// A fresh popup per attempt. Deliver messages only after navigation, just
// like the callback page, so discovery and callback failures stay independent.
function attempt(t, {
  discover = () => Response.json(methods), exchange = () => Response.json(credentials),
  navigate = send => send(callback), token, blocked = false, timeoutMs = 2000,
} = {}) {
  const requests = []
  const listeners = new Set()
  const popup = {
    closed: false, closeCalls: 0,
    close() { this.closed = true; this.closeCalls++ },
    location: {
      set href(url) {
        this.url = url
        navigate(send, popup)
      },
    },
  }
  function send(data, from = origin, source = popup) {
    for (const listener of listeners) listener({ origin: from, source, data })
  }
  const win = {
    open(url) {
      popup.location.url = url
      return blocked ? null : popup
    },
    addEventListener(type, fn) { if (type === 'message') listeners.add(fn) },
    removeEventListener(type, fn) { if (type === 'message') listeners.delete(fn) },
  }
  async function fetchImpl(url, options) {
    requests.push({ url, ...options })
    if (url === '/api/collections/users/auth-methods') return discover()
    assert.equal(url, '/api/collections/users/auth-with-oauth2')
    return exchange()
  }
  const result = signInWithOAuth({
    provider: provider.name, windowRef: win, locationRef: { origin }, token, timeoutMs, fetchImpl,
  })
  t.after(() => {
    assert.equal(listeners.size, 0)
    if (!blocked) {
      assert.equal(popup.closed, true)
      assert.equal(popup.closeCalls, 1)
    }
  })
  return { result, requests, popup }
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

for (const token of [undefined, 'existing-jwt']) {
  test(token ? 'links with the current token' : 'signs in without Authorization', async t => {
    const { result, requests, popup } = attempt(t, { token })
    assert.deepEqual(await result, credentials)
    assert.equal(popup.location.url, provider.authURL + encodeURIComponent(redirectURL))
    assert.equal(requests.length, 2)
    const post = requests[1]
    assert.equal(post.method, 'POST')
    assert.equal(post.headers.Authorization, token && 'Bearer ' + token)
    assert.deepEqual(JSON.parse(post.body), {
      provider: 'google', code: 'code', codeVerifier: 'verifier', redirectURL,
    })
  })
}

test('opens a blank popup synchronously before discovery finishes', async t => {
  let finish
  const { result, popup } = attempt(t, { discover: () => new Promise(resolve => { finish = resolve }) })
  assert.equal(popup.location.url, 'about:blank')
  assert.equal(popup.closed, false)
  finish(Response.json(methods))
  await result
  assert.equal(popup.location.url, provider.authURL + encodeURIComponent(redirectURL))
})

test('blocked popup skips discovery', async t => {
  const { result, requests } = attempt(t, { blocked: true })
  await assert.rejects(result, /blocked/)
  assert.equal(requests.length, 0)
})

for (const [label, discover, pattern] of [
  ['network failure', () => Promise.reject(Error()), /Check your connection/],
  ['server error', () => new Response(null, { status: 500 }), /Unable to load sign-in methods/],
  ['disabled', () => Response.json({ oauth2: { enabled: false } }), /not available/],
  ['bad provider list', () => Response.json({ oauth2: { providers: 'bad' } }), /not available/],
  ['bad entry', () => Response.json({ oauth2: { providers: [null, 'google', { name: 'google' }] } }), /Missing OAuth/],
  ['bad payload', () => Response.json('not-an-object'), /not available/],
]) {
  test('discovery rejects ' + label, async t => {
    const { result, popup } = attempt(t, { discover })
    await assert.rejects(result, pattern)
    assert.equal(popup.location.url, 'about:blank')
  })
}

for (const [field, pattern] of [['state', /invalid request state/], ['codeVerifier', /invalid PKCE verifier/]]) {
  for (const value of [undefined, null, '', '   ', 123]) {
    test('rejects ' + field + ' = ' + JSON.stringify(value) + ' before navigating', async t => {
      const discover = () => Response.json({ oauth2: { providers: [{ ...provider, [field]: value }] } })
      const { result, popup } = attempt(t, { discover })
      await assert.rejects(result, pattern)
      assert.equal(popup.location.url, 'about:blank')
    })
  }
}

for (const [changes, pattern] of [
  [{ state: 'wrong' }, /did not match/],
  [{ error: 'denied', errorDescription: 'User denied access' }, /User denied access/],
  [{ code: '' }, /authorization code/],
]) {
  test('callback error ' + pattern, async t => {
    const { result, requests } = attempt(t, { navigate: send => send({ ...callback, ...changes }) })
    await assert.rejects(result, pattern)
    assert.equal(requests.length, 1)
  })
}

test('ignores other origins and windows', async t => {
  const invalid = { ...callback, state: 'wrong' }
  const { result } = attempt(t, { navigate(send) {
    send(invalid, 'https://other.example')
    send(invalid, origin, {})
    send(callback)
  } })
  assert.deepEqual(await result, credentials)
})

test('reports a linking conflict', async t => {
  const exchange = () => Response.json({ message: 'Already linked' }, { status: 409 })
  await assert.rejects(attempt(t, { exchange, token: 'jwt' }).result, /Already linked/)
})

for (const [stage, options] of [
  ['discovery', { discover: stall }],
  ['JSON parsing', { discover: () => ({ ok: true, json: stall }) }],
  ['waiting for the callback', { navigate() {} }],
  ['token exchange', { exchange: stall }],
]) {
  test('timeout during ' + stage, async t => {
    const { result, requests } = attempt(t, { ...options, timeoutMs: 20 })
    await assert.rejects(result, /timed out/)
    assert.ok(requests.at(-1).signal.aborted)
  })
}

for (const [stage, options] of [['discovery', { discover: stall }], ['callback', { navigate() {} }]]) {
  test('popup closed during ' + stage, async t => {
    const { result, requests, popup } = attempt(t, options)
    popup.closed = true
    await assert.rejects(result, /closed before completing sign-in/)
    assert.ok(requests[0].signal.aborted)
  })
}

test('accepts a queued message after the close poll but before the grace period expires', async t => {
  const { result } = attempt(t, { navigate(send, popup) {
    popup.closed = true
    setTimeout(() => send(callback), 520)
  } })
  assert.deepEqual(await result, credentials)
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
  test('exchange rejects ' + label, async t => {
    const exchange = () => Response.json(payload)
    await assert.rejects(attempt(t, { exchange }).result, pattern)
  })
}

test('returns only the token and account', async t => {
  const exchange = () => Response.json({ ...credentials, meta: {} })
  assert.deepEqual(await attempt(t, { exchange }).result, credentials)
})

test('callback reports denial and never claims success before the exchange', () => {
  const messages = []
  const win = {
    location: { origin: origin, search: '?error=access_denied&state=abc' },
    opener: { postMessage: (...args) => messages.push(args) },
    setTimeout() {},
  }
  assert.match(relayOAuthCallback(win), /access_denied/)
  assert.equal(messages[0][0].error, 'access_denied')
  assert.equal(messages[0][1], origin)
  win.location.search = '?code=abc&state=xyz'
  assert.match(relayOAuthCallback(win), /finish signing in/)
  assert.equal(messages[1][0].state, 'xyz')
  win.opener = null
  assert.match(relayOAuthCallback(win), /try again/)
})
