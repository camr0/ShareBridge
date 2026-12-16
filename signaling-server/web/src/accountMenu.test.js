import assert from 'node:assert/strict'
import { test } from 'node:test'
import { initAccountMenu } from './accountMenu.js'

function setup(token) {
  const fields = { 'account-menu': { hidden: true } }
  const store = new Map(token ? [['pb_token', token]] : [])
  const field = id => fields[id] ??= { setAttribute() {}, addEventListener(type, fn) { this[type] = fn } }
  globalThis.document = { getElementById: field, addEventListener() {} }
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true, value: { getItem: key => store.get(key) ?? null, removeItem: key => store.delete(key) },
  })
  return { field, store }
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
