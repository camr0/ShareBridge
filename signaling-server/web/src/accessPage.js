import { discoverMethods, signInWithOAuth } from './oauth.js'
import { providerIcons } from './providerIcons.js'
import { takeSignInDestination } from './shareReturn.js'
import { accessPageViewState } from './signInMethods.js'

export function initAccessPage(form, mode, setError) {
  const $ = id => document.getElementById(id)
  const stack = $('oauth-stack')

  async function startOAuth(provider) {
    setError('')
    const buttons = [...stack.querySelectorAll('button')]
    buttons.forEach(button => { button.disabled = true })
    try {
      const { token } = await signInWithOAuth({ provider })
      localStorage.setItem('pb_token', token)
      window.location.href = takeSignInDestination()
    } catch (error) {
      setError(error.message || 'Sign-in failed. Please try again.')
      buttons.forEach(button => { button.disabled = false })
    }
  }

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
