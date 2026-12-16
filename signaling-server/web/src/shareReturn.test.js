import assert from 'node:assert/strict'
import { test } from 'node:test'
import { pendingShare, rememberShare, takeSignInDestination } from './shareReturn.js'

const saved = new Map()
globalThis.sessionStorage = {
  getItem: key => saved.get(key) ?? null, setItem: (key, value) => saved.set(key, value), removeItem: key => saved.delete(key),
}

globalThis.location = { search: '?share=1' }

test('returns to the share, keeping a password from the link fragment', () => {
  rememberShare('abc', 'p w#1', '/i/abc')
  assert.equal(takeSignInDestination(), '/i/abc#p%20w%231')
  rememberShare('abc', '', '/join')
  assert.equal(takeSignInDestination(), '/share/abc')
})

test('an abandoned share sign-in does not redirect a later ordinary login', t => {
  rememberShare('abc', '', '/s/abc')
  location.search = ''
  t.after(() => { location.search = '?share=1' })
  assert.equal(takeSignInDestination(), '/account')
})

for (const path of ['//evil.example', 'javascript:alert(1)', '/s//evil.example']) {
  test('ignores a stored destination that is not a share: ' + path, () => {
    saved.set('sharebridge.returnTo', path)
    assert.equal(pendingShare(), '')
    assert.equal(takeSignInDestination(), '/account')
  })
}
