import assert from 'node:assert/strict'
import { test } from 'node:test'
import { pendingShare, rememberShare, takeSignInDestination } from './shareReturn.js'

const saved = new Map()
globalThis.sessionStorage = {
  getItem: key => saved.get(key) ?? null, setItem: (key, value) => saved.set(key, value), removeItem: key => saved.delete(key),
}

test('returns to the share, keeping a password from the link fragment', () => {
  rememberShare('abc', 'p w#1', '/i/abc')
  assert.equal(takeSignInDestination(), '/i/abc#p%20w%231')
  rememberShare('abc', '', '/join')
  assert.equal(takeSignInDestination(), '/share/abc')
})

for (const path of ['https://evil.example', '//evil.example', 'javascript:alert(1)', '/account', '/s//evil.example']) {
  test('ignores a stored destination that is not a share: ' + path, () => {
    saved.set('sharebridge.returnTo', path)
    assert.equal(pendingShare(), '')
    assert.equal(takeSignInDestination(), '/account')
  })
}
