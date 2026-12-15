import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  AUTH_METHODS_LOAD_ERROR,
  NO_METHODS_MESSAGE,
  REMOVE_BLOCKED_HINT,
  accessPageMethods,
  accessPageViewState,
  canRemoveMethod,
  describeSignInMethods,
  isLastUsableMethod,
  oauthProvidersFromAuthMethods,
  passwordAuthEnabled,
  usableMethodCount,
} from './signInMethods.js'

const allAvailable = [
  { provider: 'password', available: true, linked: true },
  { provider: 'google', available: true, linked: false },
  { provider: 'github', available: true, linked: false },
]

function rowFor(rows, provider) {
  return rows.find((row) => row.provider === provider)
}

test('describeSignInMethods marks each provider row and action', () => {
  const rows = describeSignInMethods(allAvailable)
  assert.equal(rows.length, 3)

  const password = rowFor(rows, 'password')
  assert.equal(password.label, 'Password')
  assert.equal(password.badge, 'Set')
  assert.equal(password.badgeTone, 'on')
  assert.equal(password.action, 'change')
  assert.equal(password.actionLabel, 'Change')
  assert.equal(password.canRemove, false)
  assert.equal(password.removeBlocked, true)
  assert.equal(password.removeDisabledReason, REMOVE_BLOCKED_HINT)

  const google = rowFor(rows, 'google')
  assert.equal(google.badge, 'Not connected')
  assert.equal(google.badgeTone, 'off')
  assert.equal(google.action, 'connect')
  assert.equal(google.actionLabel, 'Connect')
  assert.equal(google.canRemove, false)
  assert.equal(google.removeDisabledReason, '')

  const github = rowFor(rows, 'github')
  assert.equal(github.action, 'connect')
  assert.equal(github.linked, false)
})

test('describeSignInMethods allows removal once another usable method is linked', () => {
  const methods = [
    { provider: 'password', available: true, linked: true },
    { provider: 'google', available: true, linked: true },
    { provider: 'github', available: true, linked: false },
  ]
  const rows = describeSignInMethods(methods)

  const password = rowFor(rows, 'password')
  assert.equal(password.canRemove, true)
  assert.equal(password.removeBlocked, false)
  assert.equal(password.removeDisabledReason, '')

  const google = rowFor(rows, 'google')
  assert.equal(google.badge, 'Connected')
  assert.equal(google.action, 'disconnect')
  assert.equal(google.actionLabel, 'Disconnect')
  assert.equal(google.canRemove, true)
  assert.equal(google.removeBlocked, false)

  const github = rowFor(rows, 'github')
  assert.equal(github.canRemove, false)
  assert.equal(github.action, 'connect')
})

test('describeSignInMethods marks unavailable providers', () => {
  const rows = describeSignInMethods([
    { provider: 'password', available: false, linked: true },
    { provider: 'google', available: true, linked: true },
    { provider: 'github', available: false, linked: false },
  ])

  const password = rowFor(rows, 'password')
  assert.equal(password.available, false)
  assert.equal(password.linked, true)

  const github = rowFor(rows, 'github')
  assert.equal(github.available, false)
  assert.equal(github.linked, false)
  assert.equal(github.actionLabel, 'Connect')
})

test('describeSignInMethods handles password not set yet', () => {
  const rows = describeSignInMethods([
    { provider: 'password', available: true, linked: false },
    { provider: 'google', available: true, linked: true },
    { provider: 'github', available: false, linked: false },
  ])

  const password = rowFor(rows, 'password')
  assert.equal(password.badge, 'Not set')
  assert.equal(password.action, 'set')
  assert.equal(password.actionLabel, 'Set password')
  assert.equal(password.canRemove, false)
  assert.equal(password.removeBlocked, false)

  const google = rowFor(rows, 'google')
  assert.equal(google.canRemove, false)
  assert.equal(google.removeBlocked, true)
  assert.equal(google.removeDisabledReason, REMOVE_BLOCKED_HINT)
})

test('isLastUsableMethod only counts available and linked methods', () => {
  const methods = [
    { provider: 'password', available: false, linked: true },
    { provider: 'google', available: true, linked: false },
    { provider: 'github', available: true, linked: true },
  ]
  assert.equal(usableMethodCount(methods), 1)
  assert.equal(isLastUsableMethod(methods, 'github'), true)
  assert.equal(isLastUsableMethod(methods, 'password'), false)
  assert.equal(isLastUsableMethod(methods, 'google'), false)
  assert.equal(isLastUsableMethod(methods, 'gitlab'), false)
})

test('canRemoveMethod blocks removing the only usable method', () => {
  assert.equal(canRemoveMethod(allAvailable, 'password'), false)
  assert.equal(canRemoveMethod(allAvailable, 'google'), false)
  assert.equal(
    canRemoveMethod(
      [
        { provider: 'password', available: true, linked: true },
        { provider: 'google', available: true, linked: true },
      ],
      'google',
    ),
    true,
  )
})

test('accessPageMethods builds login page buttons, divider, and password visibility', () => {
  const state = accessPageMethods({
    password: { enabled: true, identityFields: ['email'] },
    oauth2: {
      enabled: true,
      providers: [{ name: 'google', state: 's', authURL: 'https://example.test/auth?redirect_uri=' }],
    },
  })

  assert.deepEqual(state.oauthProviders, [
    { provider: 'google', label: 'Google', buttonLabel: 'Continue with Google' },
  ])
  assert.equal(state.passwordEnabled, true)
  assert.equal(state.showDivider, true)
  assert.equal(state.dividerText, 'or sign in with email')
  assert.equal(state.hasAnyMethod, true)
})

test('accessPageMethods builds register page button labels', () => {
  const state = accessPageMethods(
    {
      password: { enabled: true },
      oauth2: {
        enabled: true,
        providers: [{ name: 'github', state: 's', authURL: 'https://example.test/auth?redirect_uri=' }],
      },
    },
    { mode: 'sign-up' },
  )

  assert.deepEqual(state.oauthProviders, [
    { provider: 'github', label: 'GitHub', buttonLabel: 'Sign up with GitHub' },
  ])
  assert.equal(state.dividerText, 'or sign up with email')
})

test('accessPageMethods hides email form when password auth is disabled', () => {
  const state = accessPageMethods({
    password: { enabled: false, identityFields: ['email'] },
    oauth2: {
      enabled: true,
      providers: [{ name: 'google', state: 's' }, { name: 'github', state: 's' }],
    },
  })

  assert.equal(state.passwordEnabled, false)
  assert.equal(state.showDivider, false)
  assert.equal(state.hasAnyMethod, true)
  assert.deepEqual(
    state.oauthProviders.map((provider) => provider.provider),
    ['google', 'github'],
  )
})

test('accessPageMethods reports when no sign-in methods are configured', () => {
  const state = accessPageMethods({
    password: { enabled: false, identityFields: ['email'] },
    oauth2: { enabled: false, providers: [] },
  })

  assert.equal(state.passwordEnabled, false)
  assert.equal(state.showDivider, false)
  assert.equal(state.hasAnyMethod, false)
  assert.deepEqual(state.oauthProviders, [])
  assert.equal(state.emptyMessage, NO_METHODS_MESSAGE)
})

test('accessPageViewState starts in loading with password form hidden', () => {
  const state = accessPageViewState({ mode: 'sign-in', status: 'loading' })
  assert.equal(state.status, 'loading')
  assert.equal(state.passwordVisible, false)
  assert.equal(state.showDivider, false)
  assert.equal(state.showNoMethods, false)
  assert.equal(state.showLoading, true)
  assert.equal(state.loadingMessage, 'Loading sign-in options...')
  assert.equal(state.showError, false)
  assert.equal(state.showRetry, false)
  assert.deepEqual(state.oauthProviders, [])

  const signUp = accessPageViewState({ mode: 'sign-up', status: 'loading' })
  assert.equal(signUp.loadingMessage, 'Loading sign-up options...')
})

test('accessPageViewState shows retryable error without exposing password form', () => {
  const state = accessPageViewState({ mode: 'sign-in', status: 'error' })
  assert.equal(state.status, 'error')
  assert.equal(state.passwordVisible, false)
  assert.equal(state.showDivider, false)
  assert.equal(state.showNoMethods, false)
  assert.equal(state.showLoading, false)
  assert.equal(state.showError, true)
  assert.equal(state.showRetry, true)
  assert.equal(state.errorMessage, AUTH_METHODS_LOAD_ERROR)
  assert.deepEqual(state.oauthProviders, [])
})

test('accessPageViewState renders ready state per auth methods', () => {
  const enabled = accessPageViewState({
    status: 'ready',
    authMethods: {
      password: { enabled: true },
      oauth2: { enabled: true, providers: [{ name: 'google' }] },
    },
  })
  assert.equal(enabled.status, 'ready')
  assert.equal(enabled.passwordVisible, true)
  assert.equal(enabled.showDivider, true)
  assert.equal(enabled.showLoading, false)
  assert.equal(enabled.showError, false)
  assert.equal(enabled.showRetry, false)
  assert.equal(enabled.showNoMethods, false)
  assert.deepEqual(enabled.oauthProviders.map((entry) => entry.provider), ['google'])

  const oauthOnly = accessPageViewState({
    status: 'ready',
    mode: 'sign-up',
    authMethods: {
      password: { enabled: false },
      oauth2: { enabled: true, providers: [{ name: 'github' }] },
    },
  })
  assert.equal(oauthOnly.passwordVisible, false)
  assert.equal(oauthOnly.showDivider, false)
  assert.equal(oauthOnly.showNoMethods, false)
  assert.equal(oauthOnly.oauthProviders[0].buttonLabel, 'Sign up with GitHub')

  const none = accessPageViewState({
    status: 'ready',
    authMethods: { password: { enabled: false }, oauth2: { enabled: false, providers: [] } },
  })
  assert.equal(none.passwordVisible, false)
  assert.equal(none.showNoMethods, true)
  assert.equal(none.emptyMessage, NO_METHODS_MESSAGE)
})

test('oauthProvidersFromAuthMethods ignores providers when OAuth2 is disabled', () => {
  assert.deepEqual(
    oauthProvidersFromAuthMethods({
      oauth2: { enabled: false, providers: [{ name: 'google' }, { name: 'github' }] },
    }),
    [],
  )
  assert.deepEqual(
    oauthProvidersFromAuthMethods({
      oauth2: { enabled: true, providers: [{ name: 'github' }] },
    }),
    [{ provider: 'github', label: 'GitHub' }],
  )
  assert.equal(passwordAuthEnabled({ password: { enabled: true } }), true)
  assert.equal(passwordAuthEnabled({}), false)
})
