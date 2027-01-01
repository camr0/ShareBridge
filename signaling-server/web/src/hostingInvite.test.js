import assert from 'node:assert/strict'
import { test } from 'node:test'
import { initHostingInvite, rememberInvite } from './hostingInvite.js'

test('an invite link survives sign-up, and a failed redeem can be corrected', async t => {
  const store = new Map(), elements = new Map()
  const makeEl = () => {
    const classes = new Set()
    return {
      value: '', textContent: '', disabled: false, classes,
      classList: { toggle: (name, on) => (on ? classes.add(name) : classes.delete(name)) },
      addEventListener(type, fn) { this[type] = fn },
    }
  }
  const get = id => elements.get(id) ?? elements.set(id, makeEl()).get(id)
  const prev = { document: globalThis.document, localStorage: globalThis.localStorage }
  t.after(() => Object.assign(globalThis, prev))
  globalThis.document = { getElementById: get }
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true, writable: true,
    value: { getItem: k => store.get(k) ?? null, setItem: (k, v) => store.set(k, v), removeItem: k => store.delete(k) },
  })

  assert.equal(rememberInvite('?share=1'), false)
  assert.equal(rememberInvite('?invite=BETA-123'), true)

  const replies = [Response.json({ error: 'expired' }, { status: 400 }), Response.json({ can_host: true })]
  const sent = []
  const render = initHostingInvite({ apiRequest: async (path, options) => { sent.push([path, options.body]); return replies.shift() } })
  render(false)
  assert.equal(get('invite-code').value, 'BETA-123')
  assert.ok(get('create-key-btn').classes.has('hidden'))

  const submit = () => get('invite-form').submit({ preventDefault() {} })
  await submit()
  assert.equal(get('invite-error').textContent, 'expired')
  assert.ok(get('create-key-btn').classes.has('hidden'))

  await submit()
  assert.deepEqual(sent[1], ['/account/invite', '{"code":"BETA-123"}'])
  assert.ok(get('invite-form').classes.has('hidden'))
  assert.ok(!get('create-key-btn').classes.has('hidden'))
  assert.equal(store.size, 0)
})
