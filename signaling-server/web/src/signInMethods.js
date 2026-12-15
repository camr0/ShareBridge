import { findOAuthProvider } from './oauth.js'

export const REMOVE_BLOCKED_HINT =
  'At least one sign-in method is required. Connect another method first to remove this one.'

const labels = { password: 'Password', google: 'Google', github: 'GitHub' }

export function describeSignInMethods(methods) {
  const available = methods.filter(method => method.available && Object.hasOwn(labels, method.provider))
  const usable = available.filter(method => method.linked).length
  return available.map(({ provider, linked }) => {
    const password = provider === 'password'
    const label = labels[provider]
    const removeBlocked = linked && usable === 1
    return {
      provider, label, linked, removeBlocked,
      meta: password ? 'Sign in with your email and password' : 'Sign in with your ' + label + ' account',
      badge: password ? (linked ? 'Set' : 'Not set') : (linked ? 'Connected' : 'Not connected'),
      actionLabel: password ? (linked ? 'Change' : 'Set password') : (linked ? 'Disconnect' : 'Connect'),
    }
  })
}

// Only successful discovery can reveal the password form.
export function accessPageViewState({ mode, status, authMethods }) {
  const ready = status === 'ready'
  const passwordVisible = ready && Boolean(authMethods?.password?.enabled)
  const verb = mode === 'sign-up' ? 'Sign up' : 'Continue'
  const oauthProviders = ['google', 'github']
    .filter(provider => ready && findOAuthProvider(authMethods, provider))
    .map(provider => ({ provider, buttonLabel: verb + ' with ' + labels[provider] }))
  const names = oauthProviders.map(({ provider }) => labels[provider])
  let privacyNote = ''
  if (names.length === 1) privacyNote = names[0] + ' is only contacted when you choose it.'
  if (names.length > 1) privacyNote = names.join(' and ') + ' are only contacted when you choose them.'
  return {
    privacyNote,
    oauthProviders,
    passwordVisible,
    showDivider: passwordVisible && oauthProviders.length > 0,
    showNoMethods: ready && !passwordVisible && !oauthProviders.length,
    showLoading: status === 'loading',
    showError: status === 'error',
  }
}
