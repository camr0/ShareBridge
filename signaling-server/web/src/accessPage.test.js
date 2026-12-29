import assert from 'node:assert/strict'
import { test } from 'node:test'
import { initAccessPage } from './accessPage.js'

function setupDOM(t, { search = '', savedReturn = '' } = {}) {
  const buttons = []
  const assigned = []
  const windowListeners = new Map()
  const storageMap = new Map()
  if (savedReturn) storageMap.set('sharebridge.returnTo', savedReturn)

  function element() {
    return {
      dataset: {},
      disabled: false,
      addEventListener(type, fn) { this[type] = fn },
      querySelector: () => ({}),
      querySelectorAll: () => buttons,
      replaceChildren() { buttons.length = 0 },
      appendChild(button) { buttons.push(button) },
    }
  }

  const previous = {
    document: globalThis.document,
    window: globalThis.window,
    location: globalThis.location,
    sessionStorage: globalThis.sessionStorage,
  }
  t.after(() => Object.assign(globalThis, previous))

  globalThis.document = {
    createElement: element,
    getElementById: element,
  }
  globalThis.location = {
    origin: 'https://sharebridge.example',
    search,
    assign(url) { assigned.push(url) },
  }
  globalThis.sessionStorage = {
    getItem: key => (storageMap.has(key) ? storageMap.get(key) : null),
    setItem: (key, value) => storageMap.set(key, String(value)),
    removeItem: key => storageMap.delete(key),
  }
  globalThis.window = {
    addEventListener(type, fn) {
      if (!windowListeners.has(type)) windowListeners.set(type, [])
      windowListeners.get(type).push(fn)
    },
    dispatch(type, event = {}) {
      for (const fn of windowListeners.get(type) || []) fn(event)
    },
  }

  return { buttons, assigned, storageMap }
}

const providers = ['google', 'github'].map(name => ({
  name, state: 'state-' + name, codeVerifier: 'verifier-' + name,
  authURL: 'https://' + name + '.example/authorize?redirect_uri=',
}))

for (const [mode, selected, expectedFallback] of [
  ['sign-in', 'google', '/login'],
  ['sign-up', 'github', '/register'],
]) {
  test(mode + ' only contacts ShareBridge until a provider is selected, then redirects same tab', async t => {
    const requests = []
    const { buttons, assigned, storageMap } = setupDOM(t)
    t.mock.method(globalThis, 'fetch', async url => {
      requests.push(url)
      return Response.json({ oauth2: { enabled: true, providers } })
    })

    let feedback = ''
    await initAccessPage({}, mode, message => { feedback = message })
    assert.deepEqual(requests, ['/api/collections/users/auth-methods'])
    assert.deepEqual(assigned, [])
    assert.deepEqual(buttons.map(b => b.dataset.provider), ['google', 'github'])

    await buttons.find(b => b.dataset.provider === selected).click()
    assert.equal(feedback, '')
    assert.equal(assigned.length, 1)
    assert.equal(new URL(assigned[0]).hostname, selected + '.example')
    assert.ok(requests.every(url => url === '/api/collections/users/auth-methods'))

    const tx = JSON.parse(storageMap.get('sharebridge.oauth2'))
    assert.equal(tx.provider, selected)
    assert.equal(tx.purpose, 'signin')
    assert.equal(tx.returnTo, '/account')
    assert.equal(tx.fallbackPath, expectedFallback)
    assert.ok(buttons.every(b => b.disabled))

    // BFCache restore via Back navigation re-enables buttons.
    globalThis.window.dispatch('pageshow', { persisted: true })
    assert.ok(buttons.every(b => !b.disabled))
  })
}

test('preserves pending share returnTo and fallbackPath with ?share=1', async t => {
  const { buttons, assigned, storageMap } = setupDOM(t, {
    search: '?share=1',
    savedReturn: '/i/album123#secret',
  })
  t.mock.method(globalThis, 'fetch', async () => Response.json({ oauth2: { enabled: true, providers } }))

  await initAccessPage({}, 'sign-up', () => {})
  await buttons.find(b => b.dataset.provider === 'google').click()

  assert.equal(assigned.length, 1)
  const tx = JSON.parse(storageMap.get('sharebridge.oauth2'))
  assert.equal(tx.returnTo, '/i/album123#secret')
  assert.equal(tx.fallbackPath, '/register?share=1')
})
