import assert from 'node:assert/strict'
import { test } from 'node:test'
import { initAccountMethods } from './accountMethods.js'

function setupAccountDOM(t) {
  const buttons = []
  const assigned = []
  const windowListeners = new Map()
  const storageMap = new Map()
  const elements = new Map()

  function makeElement() {
    const classes = new Set()
    const el = {
      dataset: {},
      disabled: false,
      textContent: '',
      innerHTML: '',
      classList: {
        add: name => classes.add(name),
        remove: name => classes.delete(name),
        toggle: (name, force) => (force ? classes.add(name) : classes.delete(name)),
        has: name => classes.has(name),
      },
      setAttribute() {},
      addEventListener(type, fn) { this[type] = fn },
      reset() {},
      focus() {},
      querySelector: () => makeElement(),
      querySelectorAll: () => buttons,
      replaceChildren() {},
      appendChild(child) {
        if (child.type === 'button') buttons.push(child)
        return child
      },
    }
    return el
  }

  const previous = {
    document: globalThis.document,
    window: globalThis.window,
    location: globalThis.location,
    sessionStorage: globalThis.sessionStorage,
  }
  t.after(() => Object.assign(globalThis, previous))

  globalThis.document = {
    createElement: makeElement,
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, makeElement())
      return elements.get(id)
    },
  }
  globalThis.location = {
    origin: 'https://sharebridge.example',
    assign(url) { assigned.push(url) },
  }
  globalThis.sessionStorage = {
    getItem: key => (storageMap.has(key) ? storageMap.get(key) : null),
    setItem: (key, value) => storageMap.set(key, String(value)),
    removeItem: key => storageMap.delete(key),
  }
  globalThis.window = {
    location: globalThis.location,
    addEventListener(type, fn) {
      if (!windowListeners.has(type)) windowListeners.set(type, [])
      windowListeners.get(type).push(fn)
    },
    dispatch(type, event = {}) {
      for (const fn of windowListeners.get(type) || []) fn(event)
    },
  }

  return { buttons, assigned, storageMap, elements }
}

test('account linking starts same-tab redirect and pageshow restores non-blocked buttons', async t => {
  const { buttons, assigned, storageMap, elements } = setupAccountDOM(t)
  const providers = [
    { name: 'google', state: 'st-g', codeVerifier: 'ver-g', authURL: 'https://google.example/auth?redirect_uri=' },
  ]
  t.mock.method(globalThis, 'fetch', async () => Response.json({ oauth2: { enabled: true, providers } }))

  await initAccountMethods({
    apiRequest: async () => Response.json({
      methods: [
        { provider: 'password', available: true, linked: true },
        { provider: 'google', available: true, linked: false },
      ],
    }),
    getJWT: () => 'active-jwt',
    getUserId: () => 'user-42',
    escapeHtml: s => s,
    closeModalById: {},
  })

  const removePasswordBtn = buttons.find(b => b.textContent === 'Remove')
  const connectGoogleBtn = buttons.find(b => b.textContent === 'Connect')
  assert.equal(removePasswordBtn.disabled, true)
  assert.equal(connectGoogleBtn.disabled, false)

  await connectGoogleBtn.click()
  assert.equal(elements.get('sign-in-methods-error').textContent, '')
  assert.equal(assigned.length, 1)
  assert.equal(new URL(assigned[0]).hostname, 'google.example')
  assert.equal(connectGoogleBtn.disabled, true)

  const tx = JSON.parse(storageMap.get('sharebridge.oauth2'))
  assert.equal(tx.purpose, 'link')
  assert.equal(tx.userId, 'user-42')
  assert.equal(tx.returnTo, '/account')
  assert.equal(tx.fallbackPath, '/account')

  // BFCache restore re-enables Connect, but keeps blocked Remove disabled.
  globalThis.window.dispatch('pageshow', { persisted: true })
  assert.equal(connectGoogleBtn.disabled, false)
  assert.equal(removePasswordBtn.disabled, true)
})

test('account linking disables all non-blocked provider buttons during discovery', async t => {
  const { buttons, assigned } = setupAccountDOM(t)
  const providers = [
    { name: 'google', state: 'st-g', codeVerifier: 'ver-g', authURL: 'https://google.example/auth?redirect_uri=' },
    { name: 'github', state: 'st-gh', codeVerifier: 'ver-gh', authURL: 'https://github.example/auth?redirect_uri=' },
  ]
  let finishDiscovery
  t.mock.method(globalThis, 'fetch', () => new Promise(resolve => { finishDiscovery = resolve }))

  await initAccountMethods({
    apiRequest: async () => Response.json({
      methods: [
        { provider: 'password', available: true, linked: true },
        { provider: 'google', available: true, linked: false },
        { provider: 'github', available: true, linked: false },
      ],
    }),
    getJWT: () => 'active-jwt',
    getUserId: () => 'user-42',
    escapeHtml: s => s,
    closeModalById: {},
  })

  const connectButtons = buttons.filter(b => b.textContent === 'Connect')
  assert.equal(connectButtons.length, 2)
  const pending = connectButtons[0].click()
  assert.equal(connectButtons[0].disabled, true)
  assert.equal(connectButtons[1].disabled, true)

  finishDiscovery(Response.json({ oauth2: { enabled: true, providers } }))
  await pending
  assert.equal(assigned.length, 1)
})
