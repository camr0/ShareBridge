import { describeSignInMethods, REMOVE_BLOCKED_HINT } from './signInMethods.js'
import { signInWithOAuth } from './oauth.js'
import { providerIcons } from './providerIcons.js'

export function initAccountMethods({ apiRequest, getJWT, getUserId, escapeHtml, closeModalById }) {
  const $ = id => document.getElementById(id)
  const container = $('sign-in-methods-container')
  const form = $('password-form')
  const submit = $('password-submit-btn')
  const sectionError = $('sign-in-methods-error')
  const passwordError = $('password-modal-error')

  function showError(el, message = '') {
    el.textContent = message
    el.classList.toggle('hidden', !message)
  }

  async function request(path = '', options) {
    const response = await apiRequest('/account/sign-in-methods' + path, options)
    if (!response) return
    const data = await response.json().catch(() => ({}))
    if (!response.ok || !data.methods) throw new Error(data.error || 'Unable to load sign-in methods.')
    if (data.token) localStorage.setItem('pb_token', data.token)
    showError(sectionError)
    renderSignInMethods(data.methods)
  }

  async function toggleProvider(row, button) {
    showError(sectionError)
    button.disabled = true
    try {
      if (row.linked) {
        await request('/' + row.provider, { method: 'DELETE' })
      } else {
        const id = getUserId()
        if (!id) throw new Error('Account unavailable. Reload the page and try again.')
        const result = await signInWithOAuth({ provider: row.provider, token: getJWT() })
        if (result.record.id !== id) throw new Error('This sign-in account is already linked to another ShareBridge account.')
        localStorage.setItem('pb_token', result.token)
        await request()
      }
    } catch (error) {
      showError(sectionError, error.message)
    } finally {
      button.disabled = false
    }
  }

  function action(parent, label, className, onClick, blocked = false) {
    const button = document.createElement('button')
    button.type = 'button'
    button.className = className
    button.textContent = label
    button.disabled = blocked
    if (blocked) {
      button.title = REMOVE_BLOCKED_HINT
      button.setAttribute('aria-describedby', 'sign-in-methods-guard-hint')
    }
    button.addEventListener('click', () => onClick(button))
    parent.appendChild(button)
  }

  function renderSignInMethods(methods) {
    const rows = describeSignInMethods(methods)
    if (rows.length === 0) {
      container.innerHTML = '<div class="empty-state"><p>No sign-in methods are configured on this server.</p></div>'
      return
    }

    const list = document.createElement('ul')
    list.className = 'method-list'
    rows.forEach((row) => {
      const item = document.createElement('li')
      item.className = `method-item${row.linked ? ' linked' : ''}${row.removeBlocked ? ' row-disabled' : ''}`
      item.dataset.provider = row.provider
      item.innerHTML = `
        <div class="method-info">
          <span class="method-glyph">${providerIcons[row.provider] || ''}</span>
          <div>
            <div class="method-name">${escapeHtml(row.label)} <span class="method-badge ${row.linked ? 'on' : 'off'}">${escapeHtml(row.badge)}</span></div>
            <div class="method-meta">${escapeHtml(row.meta)}</div>
          </div>
        </div>
        <div class="method-actions"></div>
      `

      const actions = item.querySelector('.method-actions')
      if (row.provider === 'password') {
        action(actions, row.actionLabel, row.linked ? 'secondary' : '', () => openPassword(row.linked ? 'change' : 'set'))
        if (row.linked) action(actions, 'Remove', 'danger', () => openPassword('remove'), row.removeBlocked)
      } else {
        action(actions, row.actionLabel, 'secondary', button => toggleProvider(row, button), row.removeBlocked)
      }
      list.appendChild(item)
    })
    container.replaceChildren(list)

    if (rows.some((row) => row.removeBlocked)) {
      const hint = document.createElement('p')
      hint.className = 'guard-hint'
      hint.id = 'sign-in-methods-guard-hint'
      hint.innerHTML = '<svg class="ic" aria-hidden="true" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M12 8v5m0 3v.2"/></svg><span></span>'
      hint.querySelector('span').textContent = REMOVE_BLOCKED_HINT
      container.appendChild(hint)
    }
  }

  function openPassword(mode) {
    form.reset()
    form.dataset.mode = mode
    const removing = mode === 'remove'
    $('password-modal-title').textContent = { set: 'Set password', change: 'Change password', remove: 'Remove password' }[mode]
    $('password-current-field').hidden = mode === 'set'
    $('password-remove-hint').hidden = !removing
    for (const field of form.querySelectorAll('.new-password-field')) field.hidden = removing
    submit.textContent = mode === 'change' ? 'Update password' : $('password-modal-title').textContent
    submit.classList.toggle('danger', removing)
    showError(passwordError)
    $('password-modal').classList.add('visible')
    $(mode === 'set' ? 'password-new' : 'password-current').focus()
  }

  function closePassword() {
    $('password-modal').classList.remove('visible')
    form.reset()
  }

  closeModalById['password-modal'] = closePassword
  $('password-cancel-btn').addEventListener('click', closePassword)
  form.addEventListener('submit', async event => {
    event.preventDefault()
    if (submit.disabled) return
    const mode = form.dataset.mode
    const current = $('password-current').value
    const next = $('password-new').value
    const body = { current_password: mode === 'set' ? '' : current }
    if (mode !== 'set' && !current) return showError(passwordError, 'Enter your current password.')
    if (mode !== 'remove') {
      if (!next) return showError(passwordError, 'New password is required.')
      if (next.length < 8) return showError(passwordError, 'Use at least 8 characters.')
      if (next !== $('password-confirm').value) return showError(passwordError, 'Passwords do not match.')
      body.new_password = next
    }
    submit.disabled = true
    try {
      await request('/password', { method: mode === 'remove' ? 'DELETE' : 'POST', body: JSON.stringify(body) })
      closePassword()
    } catch (error) {
      showError(passwordError, error.message)
    } finally {
      submit.disabled = false
    }
  })

  if (!getJWT()) return window.location.assign('/login')
  return request().catch(error => {
    container.textContent = ''
    showError(sectionError, error.message)
  })
}
