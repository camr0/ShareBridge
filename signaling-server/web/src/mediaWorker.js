const START_TIMEOUT_MS = 15000

// Null once sw.js controls the page, else a promise for that. Until then it can
// neither take video bytes nor answer the player.
export function mediaWorkerReady(container = globalThis.navigator?.serviceWorker) {
  if (container?.controller) return null
  const failed = new Error('This browser could not start the video player')
  if (!container) return Promise.reject(failed)
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => finish(reject, failed), START_TIMEOUT_MS)
    const finish = (settle, value) => {
      clearTimeout(timer)
      container.removeEventListener('controllerchange', controlled)
      settle(value)
    }
    const controlled = () => finish(resolve)
    container.addEventListener('controllerchange', controlled)
    container.ready.then((registration) => registration.active.postMessage('claim'))
  })
}
