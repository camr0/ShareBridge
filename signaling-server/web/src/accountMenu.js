// Shows who is signed in on share pages. Stays hidden for signed-out visitors.
export function initAccountMenu({ fetchImpl = fetch, reload = () => location.reload() } = {}) {
  const $ = id => document.getElementById(id)
  const menu = $('account-menu')

  async function render() {
    menu.hidden = true
    let token, email
    try {
      token = localStorage.getItem('pb_token')
      if (!token) return
      const response = await fetchImpl('/api/account', { headers: { Authorization: 'Bearer ' + token } })
      if (!response.ok) return
      email = (await response.json()).email
      if (!email || token !== localStorage.getItem('pb_token')) return
    } catch {
      return
    }
    $('account-initial').textContent = email[0].toUpperCase()
    $('account-label').textContent = email
    $('account-email').textContent = email
    $('account-toggle').setAttribute('aria-label', 'Signed in as ' + email)
    menu.hidden = false
  }

  $('account-sign-out').addEventListener('click', () => {
    localStorage.removeItem('pb_token')
    reload()
  })
  document.addEventListener('click', event => { if (!menu.contains(event.target)) menu.open = false })
  document.addEventListener('keydown', event => {
    if (event.key !== 'Escape' || !menu.open) return
    menu.open = false
    $('account-toggle').focus()
  })
  // Follow sign-ins and sign-outs made in other tabs; a null key means storage was cleared.
  window.addEventListener('storage', event => { if (event.key === 'pb_token' || event.key === null) render() })
  return render()
}
