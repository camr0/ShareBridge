const RETURN_KEY = 'sharebridge.returnTo'
const SHARE_PATH = /^\/(?:i|s|share)\/[^/]/

export function isSharePath(path) {
  return typeof path === 'string' && SHARE_PATH.test(path)
}

export function clearPendingShare(storage = sessionStorage) {
  try {
    storage?.removeItem?.(RETURN_KEY)
  } catch {}
}

export function rememberShare(code, password = '', pathname = location.pathname) {
  const path = isSharePath(pathname) ? pathname : '/share/' + encodeURIComponent(code)
  try {
    sessionStorage.setItem(RETURN_KEY, path + (password ? '#' + encodeURIComponent(password) : ''))
  } catch {}
}

// Only a sign-in started from a share carries ?share, so an abandoned one can't redirect a later login.
export function pendingShare() {
  if (!new URLSearchParams(location.search).has('share')) return ''
  try {
    const path = sessionStorage.getItem(RETURN_KEY) || ''
    return isSharePath(path) ? path : ''
  } catch {
    return ''
  }
}

export function takeSignInDestination() {
  const path = pendingShare()
  if (path) clearPendingShare()
  return path || '/account'
}
