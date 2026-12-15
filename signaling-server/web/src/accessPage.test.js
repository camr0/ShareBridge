import assert from 'node:assert/strict'
import { test } from 'node:test'
import { initAccessPage } from './accessPage.js'

for (const [mode, selected] of [['sign-in', 'google'], ['sign-up', 'github']]) {
  test(mode + ' only contacts ShareBridge until a provider is selected', async t => {
    const requests = []
    const popups = []
    const buttons = []
    function element() {
      return {
        dataset: {},
        addEventListener(type, fn) { this[type] = fn },
        querySelector: () => ({}),
        querySelectorAll: () => buttons,
        replaceChildren() { buttons.length = 0 },
        appendChild(button) { buttons.push(button) },
      }
    }
    const providers = ['google', 'github'].map(name => ({
      name, state: 'state', codeVerifier: 'verifier',
      authURL: 'https://' + name + '.example/authorize?redirect_uri=',
    }))
    const previous = { document: globalThis.document, window: globalThis.window, location: globalThis.location }
    t.after(() => Object.assign(globalThis, previous))
    globalThis.document = {
      createElement: element,
      getElementById: element,
    }
    globalThis.location = { origin: 'https://sharebridge.example' }
    const popup = {
      location: {
        set href(value) {
          popups.push(value)
          queueMicrotask(() => window.message({
            origin: location.origin, source: popup,
            data: { type: 'sharebridge:oauth2', state: 'state', error: 'access_denied' },
          }))
        },
      },
      close() {},
    }
    globalThis.window = {
      open(url) {
        popups.push(url)
        return popup
      },
      addEventListener(type, fn) { this[type] = fn },
      removeEventListener() {},
    }
    t.mock.method(globalThis, 'fetch', async url => {
      requests.push(url)
      return Response.json({ oauth2: { enabled: true, providers } })
    })

    let feedback
    await initAccessPage({}, mode, message => { feedback = message })
    assert.deepEqual(requests, ['/api/collections/users/auth-methods'])
    assert.deepEqual(popups, [])
    assert.deepEqual(buttons.map(b => b.dataset.provider), ['google', 'github'])
    await buttons.find(b => b.dataset.provider === selected).click()
    assert.match(feedback, /access_denied/)
    assert.deepEqual(popups.map(url => new URL(url).hostname), ['', selected + '.example'])
    assert.ok(requests.every(url => url === '/api/collections/users/auth-methods'))
  })
}
