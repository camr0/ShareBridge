import assert from 'node:assert/strict'
import { test } from 'node:test'
import { initAccountMethods } from './accountMethods.js'

function setupAccountDOM(t) {
  const buttons = [], assigned = [], listeners = new Map(), store = new Map(), elements = new Map()
  const makeEl = () => {
    const classes = new Set()
    return {
      dataset: {}, disabled: false, textContent: '', innerHTML: '',
      classList: { add: n => classes.add(n), remove: n => classes.delete(n), toggle: (n, f) => (f ? classes.add(n) : classes.delete(n)) },
      setAttribute() {}, addEventListener(type, fn) { this[type] = fn }, reset() {}, focus() {},
      querySelector: () => makeEl(), querySelectorAll: () => buttons, replaceChildren() {},
      appendChild(child) { if (child.type === 'button') buttons.push(child); return child },
    }
  }
  const prev = { document: globalThis.document, window: globalThis.window, location: globalThis.location, sessionStorage: globalThis.sessionStorage }
  t.after(() => Object.assign(globalThis, prev))
  globalThis.document = { createElement: makeEl, getElementById: id => elements.get(id) ?? elements.set(id, makeEl()).get(id) }
  globalThis.location = { origin: 'https://sharebridge.example', assign: url => assigned.push(url) }
  globalThis.sessionStorage = { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: k => store.delete(k) }
  globalThis.window = {
    location: globalThis.location,
    addEventListener: (type, fn) => listeners.set(type, [...(listeners.get(type) || []), fn]),
    dispatch: (type, ev = {}) => (listeners.get(type) || []).forEach(fn => fn(ev)),
  }
  return { buttons, assigned, store, elements }
}

const providers = [
  { name: 'google', state: 'st-g', codeVerifier: 'ver-g', authURL: 'https://google.example/auth?redirect_uri=' },
  { name: 'github', state: 'st-gh', codeVerifier: 'ver-gh', authURL: 'https://github.example/auth?redirect_uri=' },
]

test('account linking starts same-tab redirect, disables all non-blocked buttons during discovery, and restores on pageshow', async t => {
  const { buttons, assigned, store, elements } = setupAccountDOM(t)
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
    getJWT: () => 'active-jwt', getUserId: () => 'user-42', escapeHtml: s => s, closeModalById: {},
  })

  const removePasswordBtn = buttons.find(b => b.textContent === 'Remove')
  const connectButtons = buttons.filter(b => b.textContent === 'Connect')
  assert.equal(removePasswordBtn.disabled, true)
  assert.equal(connectButtons.length, 2)

  const pending = connectButtons[0].click()
  assert.ok(connectButtons.every(b => b.disabled))

  finishDiscovery(Response.json({ oauth2: { enabled: true, providers } }))
  await pending
  assert.equal(elements.get('sign-in-methods-error').textContent, '')
  assert.equal(new URL(assigned[0]).hostname, 'google.example')

  const tx = JSON.parse(store.get('sharebridge.oauth2'))
  assert.deepEqual({ purpose: tx.purpose, userId: tx.userId, returnTo: tx.returnTo, fallbackPath: tx.fallbackPath },
    { purpose: 'link', userId: 'user-42', returnTo: '/account', fallbackPath: '/account' })

  globalThis.window.dispatch('pageshow', { persisted: true })
  assert.ok(connectButtons.every(b => !b.disabled))
  assert.equal(removePasswordBtn.disabled, true)
})
