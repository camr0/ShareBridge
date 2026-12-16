import assert from 'node:assert/strict'
import { test } from 'node:test'
import { initAccountMenu } from './accountMenu.js'

function setup(token) {
  const fields = { 'account-menu': { hidden: true } }
  const store = new Map(token ? [['pb_token', token]] : [])
  const field = id => fields[id] ??= { setAttribute() {}, addEventListener(type, fn) { this[type] = fn } }
  const listeners = {}
  globalThis.document = { getElementById: field, addEventListener(type, fn) { listeners[type] = fn } }
  globalThis.window = globalThis.document
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true, value: { getItem: key => store.get(key) ?? null, removeItem: key => store.delete(key) },
  })
  return { field, store, listeners }
}

test('shows the signed-in email and signs out', async () => {
  const { field, store } = setup('token')
  let reloads = 0
  await initAccountMenu({
    fetchImpl: async (url, { headers }) => {
      assert.equal(headers.Authorization, 'Bearer token')
      return { ok: true, json: async () => ({ email: 'lee@example.com' }) }
    },
    reload: () => { reloads += 1 },
  })
  assert.equal(field('account-menu').hidden, false)
  assert.equal(field('account-email').textContent, 'lee@example.com')
  field('account-sign-out').click()
  assert.equal(store.has('pb_token'), false)
  assert.equal(reloads, 1)
})

test('follows an account change in another tab, ignoring the older answer', async () => {
  const { field, store, listeners } = setup('old')
  const answers = {}
  const fetchImpl = (url, { headers }) => new Promise(resolve => {
    answers[headers.Authorization] = email => resolve({ ok: true, json: async () => ({ email }) })
  })
  initAccountMenu({ fetchImpl })
  store.set('pb_token', 'new')
  listeners.storage({ key: 'pb_token' })
  answers['Bearer new']('new@example.com')
  answers['Bearer old']('old@example.com')
  await new Promise(setImmediate)
  assert.equal(field('account-email').textContent, 'new@example.com')
  store.delete('pb_token')
  listeners.storage({ key: 'pb_token' })
  assert.equal(field('account-menu').hidden, true)
})

test('Escape closes the open menu and returns focus to its button', async () => {
  const { field, listeners } = setup('')
  let focused = 0
  field('account-toggle').focus = () => { focused += 1 }
  await initAccountMenu()
  listeners.keydown({ key: 'Escape' })
  assert.equal(focused, 0)
  field('account-menu').open = true
  listeners.keydown({ key: 'Escape' })
  assert.equal(field('account-menu').open, false)
  assert.equal(focused, 1)
})

for (const [name, token, fetchImpl] of [
  ['signed out', '', () => assert.fail('must not call the server')],
  ['expired sign-in', 'old', async () => ({ ok: false })],
  ['offline', 'token', async () => { throw new Error('offline') }],
]) {
  test('stays hidden when ' + name, async () => {
    const { field } = setup(token)
    await initAccountMenu({ fetchImpl })
    assert.equal(field('account-menu').hidden, true)
  })
}
