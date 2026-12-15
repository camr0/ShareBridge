import { test } from 'node:test'
import assert from 'node:assert/strict'
import { accessPageViewState, describeSignInMethods } from './signInMethods.js'

const password = { provider: 'password', available: true, linked: true }
const google = { provider: 'google', available: true, linked: false }
const github = { provider: 'github', available: true, linked: true }

test('account shows password and provider labels and protects the last method', () => {
  const [email, provider] = describeSignInMethods([password, google])
  assert.deepEqual([email.label, email.badge, email.actionLabel], ['Password', 'Set', 'Change'])
  assert.equal(email.actionClass, 'secondary')
  assert.equal(email.removeBlocked, true)
  assert.deepEqual([provider.label, provider.badge, provider.actionLabel], ['Google', 'Not connected', 'Connect'])
  assert.equal(provider.actionClass, 'secondary')
  assert.equal(provider.removeBlocked, false)
})

test('both linked methods can be removed when another method is available', () => {
  const rows = describeSignInMethods([password, github])
  assert.deepEqual(rows.map(row => row.removeBlocked), [false, false])
  assert.equal(rows[1].badge, 'Connected')
  assert.equal(rows[1].actionLabel, 'Disconnect')
  assert.equal(rows[1].actionClass, 'danger')
})

test('disabled and unlinked methods do not count as alternative ways to sign in', () => {
  const rows = describeSignInMethods([{ ...password, available: false }, google, github])
  assert.deepEqual(rows.map(row => row.label), ['Google', 'GitHub'])
  assert.equal(rows[1].removeBlocked, true)
})

test('an OAuth-only user can set a password', () => {
  const [email, provider] = describeSignInMethods([{ ...password, linked: false }, github])
  assert.equal(email.badge, 'Not set')
  assert.equal(email.actionLabel, 'Set password')
  assert.equal(email.actionClass, '')
  assert.equal(provider.actionClass, 'danger')
  assert.equal(provider.removeBlocked, true)
})

const authMethods = {
  password: { enabled: true },
  oauth2: { enabled: true, providers: [{ name: 'github' }, { name: 'google' }] },
}

for (const status of ['loading', 'error']) {
  test(status + ' hides sign-in controls even if old discovery data is present', () => {
    const view = accessPageViewState({ status, authMethods })
    assert.deepEqual(view.oauthProviders, [])
    assert.equal(view.privacyNote, '')
    assert.equal(view.passwordVisible, false)
    assert.equal(view.showDivider, false)
    assert.equal(view.showNoMethods, false)
    assert.equal(view.showLoading, status === 'loading')
    assert.equal(view.showError, status === 'error')
  })
}

for (const [mode, verb] of [['sign-in', 'Continue'], ['sign-up', 'Sign up']]) {
  test(mode + ' displays configured providers in order alongside the email form', () => {
    const view = accessPageViewState({ mode, status: 'ready', authMethods })
    assert.deepEqual(view.oauthProviders, [
      { provider: 'google', buttonLabel: verb + ' with Google' },
      { provider: 'github', buttonLabel: verb + ' with GitHub' },
    ])
    assert.equal(view.passwordVisible, true)
    assert.equal(view.showDivider, true)
    assert.equal(view.showNoMethods, false)
    assert.equal(view.showLoading, false)
    assert.equal(view.showError, false)
  })
}

for (const [email, oauth] of [[false, true], [true, false], [false, false]]) {
  test(`discovery with password=${email} and OAuth=${oauth}`, () => {
    const view = accessPageViewState({
      status: 'ready',
      authMethods: { password: { enabled: email }, oauth2: { ...authMethods.oauth2, enabled: oauth } },
    })
    assert.equal(view.passwordVisible, email)
    assert.equal(view.oauthProviders.length, oauth ? 2 : 0)
    assert.equal(view.showDivider, false)
    assert.equal(view.showNoMethods, !email && !oauth)
  })
}

for (const [names, expected] of [
  [[], ''],
  [['google'], 'No Google requests unless you click.'],
  [['github'], 'No GitHub requests unless you click.'],
  [['google', 'github'], 'No Google/GitHub requests unless you click.'],
]) {
  test('privacy note matches the visible buttons for ' + (names.join(' and ') || 'password only'), () => {
    const view = accessPageViewState({
      status: 'ready',
      authMethods: { password: { enabled: true }, oauth2: { enabled: true, providers: names.map(name => ({ name })) } },
    })
    assert.equal(view.privacyNote, expected)
  })
}
