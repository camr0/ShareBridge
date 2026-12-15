export const REMOVE_BLOCKED_HINT =
  'At least one sign-in method is required. Connect another method first to remove this one.'

export const NO_METHODS_MESSAGE = 'No sign-in methods are configured on this server.'

const PROVIDER_ORDER = ['password', 'google', 'github']

const PROVIDER_META = {
  password: {
    label: 'Password',
    meta: 'Sign in with your email and password',
    connectedLabel: 'Set',
    disconnectedLabel: 'Not set',
  },
  google: {
    label: 'Google',
    meta: 'Sign in with your Google account',
    connectedLabel: 'Connected',
    disconnectedLabel: 'Not connected',
  },
  github: {
    label: 'GitHub',
    meta: 'Sign in with your GitHub account',
    connectedLabel: 'Connected',
    disconnectedLabel: 'Not connected',
  },
}

export function isUsableMethod(method) {
  return Boolean(method && method.available && method.linked)
}

export function usableMethodCount(methods = []) {
  return methods.filter(isUsableMethod).length
}

export function isLastUsableMethod(methods, provider) {
  const target = methods.find((method) => method.provider === provider)
  return Boolean(target && isUsableMethod(target) && usableMethodCount(methods) === 1)
}

export function canRemoveMethod(methods, provider) {
  const target = methods.find((method) => method.provider === provider)
  if (!target || !target.linked) return false
  return !isLastUsableMethod(methods, provider)
}

export function describeSignInMethods(methods = []) {
  const byProvider = new Map(methods.map((method) => [method.provider, method]))

  return PROVIDER_ORDER.map((provider) => {
    const meta = PROVIDER_META[provider]
    const method = byProvider.get(provider) || { provider, available: false, linked: false }
    const available = Boolean(method.available)
    const linked = Boolean(method.linked)
    const lastUsable = isLastUsableMethod(methods, provider)
    const isPassword = provider === 'password'

    let action = null
    let actionLabel = ''
    if (linked) {
      action = isPassword ? 'change' : 'disconnect'
      actionLabel = isPassword ? 'Change' : 'Disconnect'
    } else {
      action = isPassword ? 'set' : 'connect'
      actionLabel = isPassword ? 'Set password' : 'Connect'
    }

    return {
      provider,
      label: meta.label,
      meta: meta.meta,
      available,
      linked,
      badge: linked ? meta.connectedLabel : meta.disconnectedLabel,
      badgeTone: linked ? 'on' : 'off',
      action,
      actionLabel,
      canRemove: linked && !lastUsable,
      removeBlocked: linked && lastUsable,
      removeDisabledReason: lastUsable ? REMOVE_BLOCKED_HINT : '',
    }
  })
}

export function oauthProvidersFromAuthMethods(authMethods) {
  const oauth2 = authMethods && authMethods.oauth2
  if (!oauth2 || oauth2.enabled === false) return []
  const providers = oauth2.providers || []
  return PROVIDER_ORDER.filter((provider) => provider !== 'password')
    .map((provider) => {
      const info = providers.find((candidate) => candidate.name === provider)
      if (!info) return null
      return { provider, label: PROVIDER_META[provider].label }
    })
    .filter(Boolean)
}

export function passwordAuthEnabled(authMethods) {
  return Boolean(authMethods && authMethods.password && authMethods.password.enabled)
}

export function accessPageMethods(authMethods, { mode = 'sign-in' } = {}) {
  const oauthProviders = oauthProvidersFromAuthMethods(authMethods)
  const passwordEnabled = passwordAuthEnabled(authMethods)
  const actionVerb = mode === 'sign-up' ? 'Sign up' : 'Continue'

  return {
    oauthProviders: oauthProviders.map((entry) => ({
      ...entry,
      buttonLabel: `${actionVerb} with ${entry.label}`,
    })),
    passwordEnabled,
    showDivider: passwordEnabled && oauthProviders.length > 0,
    dividerText: mode === 'sign-up' ? 'or sign up with email' : 'or sign in with email',
    hasAnyMethod: passwordEnabled || oauthProviders.length > 0,
    emptyMessage: NO_METHODS_MESSAGE,
  }
}
