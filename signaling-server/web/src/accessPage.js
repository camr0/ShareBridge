import { discoverMethods, startOAuthRedirect } from './oauth.js'
import { providerIcons } from './providerIcons.js'
import { pendingShare } from './shareReturn.js'
import { accessPageViewState } from './signInMethods.js'

export function initAccessPage(form, mode, setError) {
  const $ = id => document.getElementById(id)
  const stack = $('oauth-stack')

  function setButtonsDisabled(disabled) {
    for (const button of stack.querySelectorAll('button')) {
      button.disabled = disabled
    }
  }

  async function startOAuth(provider) {
    setError('')
    setButtonsDisabled(true)
    try {
      const share = pendingShare()
      const basePath = mode === 'sign-up' ? '/register' : '/login'
      await startOAuthRedirect({
        provider,
        purpose: 'signin',
        returnTo: share || '/account',
        fallbackPath: basePath + (share ? '?share=1' : ''),
      })
    } catch (error) {
      setError(error.message || 'Sign-in failed. Please try again.')
      setButtonsDisabled(false)
    }
  }

  window.addEventListener('pageshow', () => setButtonsDisabled(false))

  function render(status, authMethods) {
    const view = accessPageViewState({ mode, status, authMethods })
    const privacy = $('oauth-privacy')
    privacy.hidden = !view.privacyNote
    privacy.textContent = view.privacyNote
    stack.replaceChildren()
    for (const { provider, buttonLabel } of view.oauthProviders) {
      const button = document.createElement('button')
      button.type = 'button'
      button.className = 'oauth-btn'
      button.dataset.provider = provider
      button.innerHTML = providerIcons[provider] + '<span></span>'
      button.querySelector('span').textContent = buttonLabel
      button.addEventListener('click', () => startOAuth(provider))
      stack.appendChild(button)
    }
    form.hidden = !view.passwordVisible
    $('auth-loading').hidden = !view.showLoading
    $('auth-divider').hidden = !view.showDivider
    $('no-methods').hidden = !view.showNoMethods
    $('auth-methods-error').hidden = !view.showError
  }

  async function load() {
    render('loading')
    try {
      render('ready', await discoverMethods())
    } catch {
      render('error')
    }
  }

  $('auth-methods-retry').addEventListener('click', load)
  return load()
}
