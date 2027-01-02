let thumbnailRequestSequence = 0

const THUMBNAIL_WINDOW_SIZE = 120
const LIGHTBOX_PLACEHOLDER_SRC = 'data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=='
// lightGallery 3.0.0 removed the lg icon font in favor of inline SVGs injected during buildStructure().
// Because ShareBridge mounts its custom download button after init, include the matching SVG markup directly.
const LIGHTBOX_DOWNLOAD_ICON_HTML = '<span class="lg-ci lg-ci-download" aria-hidden="true"><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1024 1024" fill="currentColor"><path transform="translate(0, 960) scale(1, -1)" d="M170 128.667h684v-86h-684v86zM682 384.667l-170-172-170 172h128v426h84v-426h128z"/></svg></span>'
const HTML_ESCAPES = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }
const isVideoItem = (item) => Boolean(item?.mimeType?.startsWith('video/'))

export function createGalleryController({
  root,
  lightGallery = globalThis.lightGallery,
  createObjectURL = URL.createObjectURL,
  revokeObjectURL = URL.revokeObjectURL,
  clearRefreshTimeout = globalThis.clearTimeout?.bind(globalThis),
  createIntersectionObserver = typeof globalThis.IntersectionObserver === 'function'
    ? (callback, options) => new globalThis.IntersectionObserver(callback, options)
    : null,
  lightboxRoot = globalThis.document,
  onThumbnailBatchRequest,
  onPreviewRequest,
  onPreviewClose,
  onDownloadRequest,
  onAlbumDownloadRequest,
}) {
  const state = {
    items: [],
    thumbs: new Map(),
    urls: new Map(),
    previewRequests: new Set(),
    lightbox: null,
    loadedThumbs: 0,
    unavailableThumbs: 0,
    refreshTimer: null,
    activePreviewID: '',
    lightboxGrid: null,
    lightboxDownloadButton: null,
    videoPlaybackSequence: 0,
    albumDownloadPhase: 'idle',
    albumDownloadPartIndex: undefined,
    albumDownloadPartCount: undefined,
    albumDownloadProgress: undefined,
    thumbnailMode: '',
    renderedCount: 0,
    requestedThumbs: 0,
    inFlight: null,
    terminalIndices: new Set(),
    unavailableIndices: new Set(),
    pendingSuccessfulIndices: new Set(),
    observer: null,
    pendingExpansion: false,
    retryBatch: null,
    pullRequestErrored: false,
    initialPullUnresolved: false,
    generation: 0,
    ownedURLKeys: new Set(),
  }

  const createEl = (tag) => lightboxRoot?.createElement?.(tag) ?? globalThis.document?.createElement?.(tag)
  const getThumbUrl = (id) => state.urls.get(`thumb:${id}`)
    || root.querySelector?.(`[data-gallery-id="${cssEscape(id)}"]`)?.dataset?.src

  function setOwnedUrl(key, url) {
    const previousUrl = state.urls.get(key)
    if (previousUrl) revokeObjectURL(previousUrl)
    state.urls.set(key, url)
    state.ownedURLKeys.add(key)
  }

  const handleClick = (event) => {
    const target = event.target
    if (target?.closest?.('.gallery-load-more')) {
      event.preventDefault?.()
      requestNextWindow()
      return
    }
    if (target?.closest?.('.gallery-download-all')) {
      event.preventDefault?.()
      event.stopPropagation?.()
      onAlbumDownloadRequest?.()
      return
    }
    const download = target?.closest?.('.gallery-download')
    if (download?.dataset?.galleryId) {
      event.preventDefault?.()
      event.stopPropagation?.()
      onDownloadRequest?.(download.dataset.galleryId)
      return
    }
    const item = target?.closest?.('[data-gallery-index]') || target?.closest?.('[data-gallery-id]')
    const galleryId = item?.dataset?.galleryId
    if (!galleryId) return
    const globalIndex = Number(item.dataset.galleryIndex)
    const index = Number.isInteger(globalIndex)
      ? globalIndex
      : state.items.findIndex((galleryItem) => galleryItem.id === galleryId)
    if (index >= 0) {
      state.lightbox?.openGallery?.(index)
      requestPreviewByIndex(index)
    } else {
      state.activePreviewID = galleryId
      ensureLightboxDownloadButton()
      onPreviewRequest?.(galleryId, { priority: 'active' })
    }
  }

  const handleLightboxSlide = (event) => {
    const index = Number(event.detail?.index)
    if (Number.isInteger(index)) requestPreviewByIndex(index)
  }

  const pauseCurrentSlideVideos = () => {
    for (const video of lightboxRoot?.querySelectorAll?.('.lg-current video') || []) video.pause?.()
  }

  const handleLightboxBeforeSlide = (event) => {
    pauseCurrentSlideVideos()
    handleLightboxSlide(event)
  }

  let lockedScrollY = null

  const lockBackgroundScroll = () => {
    if (lockedScrollY !== null) return
    const doc = lightboxRoot ?? globalThis.document
    const body = doc?.body
    if (!body?.style) return
    lockedScrollY = globalThis.window?.scrollY || 0
    body.classList?.add?.('lg-scroll-lock')
    body.style.position = 'fixed'
    body.style.top = `-${lockedScrollY}px`
    body.style.left = '0'
    body.style.right = '0'
  }

  const unlockBackgroundScroll = () => {
    if (lockedScrollY === null) return
    const scrollY = lockedScrollY
    lockedScrollY = null
    const doc = lightboxRoot ?? globalThis.document
    const body = doc?.body
    if (body?.style) {
      body.classList?.remove?.('lg-scroll-lock')
      body.style.position = ''
      body.style.top = ''
      body.style.left = ''
      body.style.right = ''
    }
    globalThis.window?.scrollTo?.(0, scrollY)
  }

  const handleLightboxClose = () => {
    unlockBackgroundScroll()
    leaveVideo()
  }

  // The app keeps loading a video, or keeps it queued, until it is closed.
  function leaveVideo() {
    const id = state.activePreviewID
    if (!isVideoItem(state.items.find((candidate) => candidate.id === id))) return
    forgetPreview(id)
    state.activePreviewID = ''
    onPreviewClose?.(id)
  }

  // A video's bytes go away with its preview, so showing it again needs a new request and player.
  function forgetPreview(id) {
    state.urls.delete(`preview:${id}`)
    state.previewRequests.delete(id)
    if (state._lastVideoID === id) state._lastVideoID = ''
  }

  const LIGHTBOX_EVENTS = [
    ['lgBeforeOpen', lockBackgroundScroll],
    ['lgAfterOpen', handleLightboxSlide],
    ['lgBeforeSlide', handleLightboxBeforeSlide],
    ['lgAfterSlide', handleLightboxSlide],
    ['lgBeforeClose', pauseCurrentSlideVideos],
    ['lgAfterClose', handleLightboxClose],
  ]

  root.addEventListener?.('click', handleClick)

  function resetSessionState() {
    state.generation += 1
    destroyLightbox()
    state.observer?.disconnect?.()
    state.observer = null
    cancelLightboxRefresh()
    revokeAllUrls()
    state.pendingExpansion = false
    state.retryBatch = null
    state.pullRequestErrored = false
    state.initialPullUnresolved = false
    state.pendingSuccessfulIndices.clear()
  }

  function handleThumbnailList(msg) {
    resetSessionState()
    state.items = msg.items || []
    state.thumbnailMode = msg.thumbnailMode === 'pull-v1' ? 'pull-v1' : ''
    state.thumbs.clear()
    state.previewRequests.clear()
    state.terminalIndices.clear()
    state.unavailableIndices.clear()
    state.activePreviewID = ''
    state._lastVideoID = ''
    state.loadedThumbs = 0
    state.unavailableThumbs = 0
    state.requestedThumbs = 0
    state.inFlight = null
    const isPull = state.thumbnailMode === 'pull-v1'
    const initialCount = isPull ? Math.min(THUMBNAIL_WINDOW_SIZE, state.items.length) : state.items.length
    state.initialPullUnresolved = isPull && initialCount > 0
    state.renderedCount = initialCount
    root.innerHTML = renderGalleryShell(
      msg.albumName || 'Shared album',
      msg.albumDescription || '',
      state.items.slice(0, initialCount),
      { totalCount: state.items.length, progressive: isPull },
    )
    setAlbumDownloadState({
      phase: state.albumDownloadPhase,
      partIndex: state.albumDownloadPartIndex,
      partCount: state.albumDownloadPartCount,
      progress: state.albumDownloadProgress,
    })
    updateThumbnailProgress()
    initLightbox()
    initObserver()
    updateLoadMoreButton()
    if (isPull && initialCount > 0) requestBatch(0, initialCount)
  }

  function handleThumbnailData(index, payload) {
    const item = state.items[index]
    if (!item) return
    if (state.thumbnailMode === 'pull-v1') {
      const range = state.inFlight
      const inActiveRange = range && index >= range.start && index < range.start + range.count
      const acceptingLegacyFallback = state.pullRequestErrored && !range
      if (
        (!inActiveRange && !state.pendingSuccessfulIndices.has(index) && !acceptingLegacyFallback && !state.initialPullUnresolved)
        || state.terminalIndices.has(index)
        || state.thumbs.has(item.id)
      ) return
    }
    const firstLoad = !state.thumbs.has(item.id)
    state.thumbs.set(item.id, true)
    const url = createObjectURL(new Blob([payload], { type: 'image/jpeg' }))
    setOwnedUrl(`thumb:${item.id}`, url)
    const escapedId = cssEscape(item.id)
    const img = root.querySelector?.(`[data-thumb-id="${escapedId}"]`)
    if (img) img.src = url
    const galleryItem = root.querySelector?.(`[data-gallery-id="${escapedId}"]`)
    if (galleryItem?.dataset) {
      galleryItem.dataset.src = url
      galleryItem.dataset.downloadUrl = url
    }
    const lightboxItem = state.lightbox?.galleryItems?.[index]
    if (lightboxItem) {
      lightboxItem.thumb = url
      if (isVideoItem(item)) lightboxItem.poster = url
      else if (!state.urls.has(`preview:${item.id}`)) lightboxItem.src = url
    }
    if (firstLoad) {
      state.loadedThumbs += 1
      state.pendingSuccessfulIndices.delete(index)
      if (state.thumbnailMode === 'pull-v1') state.terminalIndices.add(index)
      updateThumbnailProgress()
    }
  }

  function handleThumbnailComplete(msg) {
    if (state.thumbnailMode === 'pull-v1') {
      if (!state.pullRequestErrored) return
      state.thumbnailMode = ''
      state.inFlight = null
      state.retryBatch = null
      state.pendingExpansion = false
      if (state.renderedCount < state.items.length) {
        root.querySelector?.('.gallery-grid')?.insertAdjacentHTML?.(
          'beforeend',
          renderItems(state.items.slice(state.renderedCount), state.renderedCount),
        )
        state.renderedCount = state.items.length
      }
      updateLoadMoreButton()
    }
    state.unavailableThumbs = Math.max(0, Number(msg.failed) || 0)
    updateThumbnailProgress()
  }

  function handleThumbnailBatchComplete(msg) {
    const range = state.inFlight
    if (
      !range
      || msg.request_id !== range.requestId
      || !Number.isInteger(msg.start) || msg.start !== range.start
      || !Number.isInteger(msg.count) || msg.count !== range.count
    ) return false
    const failedIndices = new Set(Array.isArray(msg.failed_indices) ? msg.failed_indices : [])
    state.initialPullUnresolved = false
    for (let index = range.start; index < range.start + range.count; index++) {
      const item = state.items[index]
      if (!item) continue
      if (failedIndices.has(index)) {
        state.terminalIndices.add(index)
        state.pendingSuccessfulIndices.delete(index)
        if (!state.thumbs.has(item.id)) {
          state.unavailableIndices.add(index)
          markThumbnailUnavailable(index)
        }
      } else if (!state.thumbs.has(item.id)) {
        state.pendingSuccessfulIndices.add(index)
      } else {
        state.terminalIndices.add(index)
      }
    }
    state.unavailableThumbs = state.unavailableIndices.size
    state.inFlight = null
    updateThumbnailProgress()
    updateLoadMoreButton()
    if (state.pendingExpansion) {
      state.pendingExpansion = false
      requestNextWindow()
    }
    return true
  }

  function handleThumbnailBatchError(msg) {
    const range = state.inFlight
    if (!range || msg.request_id !== range.requestId) return false
    state.inFlight = null
    state.requestedThumbs = Math.max(0, state.requestedThumbs - range.count)
    state.pendingExpansion = false
    state.retryBatch = { start: range.start, count: range.count }
    state.pullRequestErrored = true
    state.initialPullUnresolved = false
    updateThumbnailProgress()
    updateLoadMoreButton()
    return true
  }

  function setAlbumDownloadState({ phase = 'idle', partIndex, partCount, progress, detail } = {}) {
    state.albumDownloadPhase = phase
    state.albumDownloadPartIndex = partIndex
    state.albumDownloadPartCount = partCount
    state.albumDownloadProgress = progress
    const hasParts = Boolean(partIndex && partCount > 1)
    const percent = phase === 'downloading' && progress !== undefined ? `${Math.floor(progress * 100)}%` : ''
    const downloadingLabel = hasParts
      ? `Downloading ${partIndex}/${partCount}${percent && ` · ${percent}`}`
      : `Downloading${percent ? ` ${percent}` : '…'}`
    const phases = {
      starting: ['Starting…', 'Starting album download', true, true],
      downloading: [
        downloadingLabel,
        hasParts ? `Downloading album part ${partIndex} of ${partCount}` : 'Downloading album',
        true,
        true,
      ],
      failed: ['Retry Download', 'Album download failed', false, state.items.length === 0],
      complete: ['Download Complete', 'Album download complete', false, state.items.length === 0],
    }
    const [label, announcement, busy, disabled] = phases[phase]
      || ['Download all', 'Ready to download album', false, state.items.length === 0]
    const button = root.querySelector?.('.gallery-download-all')
    if (button) {
      button.textContent = label
      button.disabled = disabled
      button.setAttribute?.('aria-busy', String(busy))
      button.style?.setProperty?.('--progress', percent || '0%')
    }
    const summary = root.querySelector?.('.gallery-summary > span')
    if (summary) summary.textContent = detail || itemCountLabel(state.items.length)
    const liveStatus = root.querySelector?.('.gallery-download-all-status')
    // Rewriting identical text makes some screen readers announce it again.
    if (liveStatus && liveStatus.textContent !== announcement) liveStatus.textContent = announcement
  }

  function handlePreviewData(id, payload, mimeType = 'image/jpeg') {
    state.previewRequests.delete(id)
    const galleryItem = root.querySelector?.(`[data-gallery-id="${cssEscape(id)}"]`)
    const index = state.items.findIndex((item) => item.id === id)
    const lightboxItem = index >= 0 ? state.lightbox?.galleryItems?.[index] : null

    if (mimeType?.startsWith('video/')) {
      const url = `/media/${encodeURIComponent(id)}`
      state.urls.set(`preview:${id}`, url)
      if (galleryItem?.dataset) {
        galleryItem.dataset.video = JSON.stringify([{ src: url, type: 'video/mp4' }])
        galleryItem.dataset.src = url
        galleryItem.dataset.downloadUrl = 'false'
      }
      if (lightboxItem) {
        lightboxItem.src = url
        lightboxItem.video = JSON.stringify([{ src: url, type: mimeType }])
        lightboxItem.downloadUrl = 'false'
      }
      if (state.activePreviewID === id) showVideoInLightbox(url)
      return
    }

    const url = createObjectURL(new Blob([payload], { type: mimeType }))
    setOwnedUrl(`preview:${id}`, url)
    if (galleryItem?.dataset) {
      galleryItem.dataset.src = url
      galleryItem.dataset.downloadUrl = 'false'
    }
    if (lightboxItem) {
      lightboxItem.src = url
      lightboxItem.downloadUrl = 'false'
    }
    if (index >= 0) {
      for (const image of lightboxRoot?.querySelectorAll?.(`.lg-object[data-index="${index}"]`) || []) {
        image.src = url
      }
    }
    if (state.activePreviewID === id) {
      const activeImage = lightboxRoot?.querySelector?.('.lg-current .lg-object')
      if (activeImage) activeImage.src = url
    }
  }

  function destroy() {
    resetSessionState()
    root.removeEventListener?.('click', handleClick)
  }

  function initLightbox() {
    if (!lightGallery || !root.querySelector) return
    const grid = root.querySelector('.gallery-grid')
    if (!grid) return
    state.lightbox = lightGallery(grid, {
      dynamic: true,
      dynamicEl: state.items.map(createDynamicLightboxItem),
      download: false,
      closeOnTap: false,
      resetScrollPosition: false,
      mobileSettings: {
        controls: false,
        showCloseIcon: true,
        download: false,
      },
    })
    state.lightboxGrid = grid
    for (const [evt, fn] of LIGHTBOX_EVENTS) grid.addEventListener?.(evt, fn)
  }

  function destroyLightbox() {
    unlockBackgroundScroll()
    for (const [evt, fn] of LIGHTBOX_EVENTS) state.lightboxGrid?.removeEventListener?.(evt, fn)
    state.lightboxGrid = null
    state.lightboxDownloadButton = null
    state.lightbox?.destroy?.()
    state.lightbox = null
    cancelLightboxRefresh()
  }

  function revokeAllUrls() {
    const revoked = new Set()
    for (const key of state.ownedURLKeys) {
      const url = state.urls.get(key)
      if (url && !revoked.has(url)) {
        revokeObjectURL(url)
        revoked.add(url)
      }
    }
    state.urls.clear()
    state.ownedURLKeys.clear()
  }

  function updateThumbnailProgress() {
    const total = state.items.length
    const completed = Math.min(total, state.loadedThumbs + state.unavailableThumbs)
    const isPull = state.thumbnailMode === 'pull-v1'
    const progressTotal = isPull ? state.requestedThumbs : total
    const pct = progressTotal === 0 ? 100 : Math.min(100, Math.round((completed / progressTotal) * 100))
    const text = root.querySelector?.('.gallery-progress-text')
    const fill = root.querySelector?.('.gallery-progress-fill')
    const progress = root.querySelector?.('.gallery-progress')
    if (text) {
      text.textContent = isPull
        ? `${state.requestedThumbs} requested · ${state.loadedThumbs} loaded · ${state.unavailableThumbs} unavailable · ${total} total`
        : state.unavailableThumbs > 0
          ? `${state.loadedThumbs} / ${total} thumbnails (${state.unavailableThumbs} unavailable)`
          : `${state.loadedThumbs} / ${total} thumbnails`
    }
    if (fill?.style) fill.style.width = `${pct}%`
    const finished = isPull
      ? state.renderedCount >= total && !state.inFlight && completed >= state.requestedThumbs
      : total > 0 && completed >= total
    if (progress?.classList) {
      if (finished) progress.classList.add('hidden')
      else progress.classList.remove('hidden')
    }
  }

  function requestBatch(start, count, onAccepted) {
    if (state.thumbnailMode !== 'pull-v1' || state.inFlight || count <= 0) return false
    thumbnailRequestSequence += 1
    const generation = state.generation
    const request = {
      type: 'thumbnail_batch_request',
      request_id: `thumb-${Date.now().toString(36)}-${thumbnailRequestSequence}`,
      start,
      count,
    }
    state.inFlight = { requestId: request.request_id, start, count }
    state.requestedThumbs += count
    updateThumbnailProgress()
    updateLoadMoreButton()
    const isCurrent = () => state.generation === generation && state.inFlight?.requestId === request.request_id
    const rollback = () => {
      if (!isCurrent()) return
      state.inFlight = null
      state.requestedThumbs = Math.max(0, state.requestedThumbs - count)
      state.pendingExpansion = false
      state.retryBatch = { start, count, onAccepted }
      updateThumbnailProgress()
      updateLoadMoreButton()
    }
    const accept = () => {
      if (!isCurrent()) return
      state.retryBatch = null
      onAccepted?.()
      updateLoadMoreButton()
    }
    let result
    try {
      result = onThumbnailBatchRequest?.(request)
    } catch {
      rollback()
      return false
    }
    if (result && typeof result.then === 'function') {
      Promise.resolve(result).then((accepted) => (accepted === false ? rollback() : accept()), rollback)
      return true
    }
    if (result === false) {
      rollback()
      return false
    }
    accept()
    return true
  }

  function requestNextWindow() {
    if (state.thumbnailMode !== 'pull-v1') return false
    if (state.inFlight) {
      state.pendingExpansion = true
      return false
    }
    if (state.retryBatch) {
      const { start, count, onAccepted } = state.retryBatch
      return requestBatch(start, count, onAccepted)
    }
    if (state.renderedCount >= state.items.length) return false
    const start = state.renderedCount
    const count = Math.min(THUMBNAIL_WINDOW_SIZE, state.items.length - start)
    return requestBatch(start, count, () => {
      root.querySelector?.('.gallery-grid')?.insertAdjacentHTML?.(
        'beforeend',
        renderItems(state.items.slice(start, start + count), start),
      )
      state.renderedCount += count
    })
  }

  function updateLoadMoreButton() {
    const button = root.querySelector?.('.gallery-load-more')
    if (!button) return
    const atEnd = state.renderedCount >= state.items.length && !state.retryBatch
    const busy = Boolean(state.inFlight)
    button.disabled = busy || atEnd
    button.hidden = atEnd
    button.textContent = busy ? 'Loading thumbnails…' : 'Load more'
    button.setAttribute?.('aria-busy', String(busy))
  }

  function initObserver() {
    if (state.thumbnailMode !== 'pull-v1' || !createIntersectionObserver) return
    const sentinel = root.querySelector?.('.gallery-sentinel')
    if (!sentinel) return
    state.observer = createIntersectionObserver((entries) => {
      if (entries.some((entry) => entry.isIntersecting)) requestNextWindow()
    }, { rootMargin: '400px 0px' })
    state.observer?.observe?.(sentinel)
  }

  function markThumbnailUnavailable(index) {
    const tile = root.querySelector?.(`[data-gallery-index="${index}"]`)
    tile?.classList?.add?.('gallery-item-unavailable')
    tile?.setAttribute?.('aria-disabled', 'true')
    const img = tile?.querySelector?.('img')
    if (img) img.alt = `${state.items[index]?.name || 'Asset'} thumbnail unavailable`
  }

  function cancelLightboxRefresh() {
    if (state.refreshTimer == null) return
    clearRefreshTimeout?.(state.refreshTimer)
    state.refreshTimer = null
  }

  function requestPreviewByIndex(index) {
    const item = state.items[index]
    if (!item) return
    if (state.activePreviewID !== item.id) leaveVideo()
    state.activePreviewID = item.id
    ensureLightboxDownloadButton()
    const existingPreviewUrl = state.urls.get(`preview:${item.id}`)
    if (existingPreviewUrl) {
      if (isVideoItem(item)) showVideoInLightbox(existingPreviewUrl)
      else {
        const activeImage = lightboxRoot?.querySelector?.('.lg-current .lg-object')
        if (activeImage) activeImage.src = existingPreviewUrl
      }
    } else {
      if (isVideoItem(item)) showVideoInLightbox(null)
      requestPreviewForItem(item, 'active')
    }
    requestPreviewForItem(state.items[index - 1], 'preload')
    requestPreviewForItem(state.items[index + 1], 'preload')
  }

  function showVideoInLightbox(url) {
    const id = state.activePreviewID
    const itemIndex = state.items.findIndex((item) => item.id === id)
    let attempts = 0
    const tryShow = () => {
      if (state.activePreviewID !== id) return
      const currentSlide = lightboxRoot?.querySelector?.('.lg-current')
      const datasetIndex = Number(currentSlide?.dataset?.index)
      const currentIndex = Number.isInteger(datasetIndex)
        ? datasetIndex
        : Number(currentSlide?.id?.match?.(/-(\d+)$/)?.[1])
      if (Number.isInteger(currentIndex) && currentIndex !== itemIndex) return

      let imgWrap = currentSlide?.querySelector?.('.lg-img-wrap')
        || lightboxRoot?.querySelector?.('.lg-current .lg-img-wrap')
      if (!imgWrap) {
        if (currentSlide && (imgWrap = createEl('div'))) {
          // LightGallery can replace a revisited video slide with only its error message.
          imgWrap.className = 'lg-img-wrap'
          currentSlide.innerHTML = ''
          currentSlide.appendChild?.(imgWrap)
        } else {
          if (++attempts < 10) setTimeout(tryShow, 50)
          return
        }
      }
      const existing = imgWrap.querySelector('video.lg-video')
      if (existing && state._lastVideoID === id) {
        if (url && existing._sharebridgeMediaUrl !== url) {
          existing._sharebridgeMediaUrl = url
          existing.src = freshVideoPlaybackURL(url)
        } else if (!url) {
          const thumbUrl = getThumbUrl(id)
          if (thumbUrl) existing.poster = thumbUrl
        }
        return
      }
      imgWrap.innerHTML = ''
      const video = createEl('video')
      if (!video) return
      video.className = 'lg-object lg-video'
      video.controls = true
      // Set before the source is known: the first open mounts a placeholder and adds src later.
      video.autoplay = true
      video.playsInline = true
      video.setAttribute('playsinline', '')
      Object.assign(video.style, { maxWidth: '100%', maxHeight: '80vh', margin: '0 auto', objectFit: 'contain' })
      if (url) {
        video._sharebridgeMediaUrl = url
        video.src = freshVideoPlaybackURL(url)
      } else {
        const thumbUrl = getThumbUrl(id)
        if (thumbUrl) video.poster = thumbUrl
      }
      imgWrap.appendChild(video)
      state._lastVideoID = id
    }
    tryShow()
  }

  function freshVideoPlaybackURL(url) {
    state.videoPlaybackSequence += 1
    return `${url}${url.includes('?') ? '&' : '?'}play=${state.videoPlaybackSequence}`
  }

  function requestPreviewForItem(item, priority) {
    if (!item || state.urls.has(`preview:${item.id}`) || state.previewRequests.has(item.id)) return
    if (priority === 'preload' && isVideoItem(item)) return
    state.previewRequests.add(item.id)
    onPreviewRequest?.(item.id, { priority, mimeType: item.mimeType })
  }

  function ensureLightboxDownloadButton() {
    const toolbar = lightboxRoot?.querySelector?.('.lg-toolbar')
    if (!toolbar) return
    const existing = toolbar.querySelector?.('.sharebridge-lightbox-download')
    if (existing) {
      state.lightboxDownloadButton = existing
      return
    }
    const button = createEl('button')
    if (!button) return
    button.type = 'button'
    button.className = 'lg-icon lg-download lg-icon-custom sharebridge-lightbox-download'
    button.title = 'Download'
    button.setAttribute?.('aria-label', 'Download')
    button.textContent = ''
    button.innerHTML = LIGHTBOX_DOWNLOAD_ICON_HTML
    button.addEventListener?.('click', (event) => {
      event.preventDefault?.()
      if (state.activePreviewID) onDownloadRequest?.(state.activePreviewID)
    })
    toolbar.appendChild?.(button)
    state.lightboxDownloadButton = button
  }

  return {
    handleThumbnailList,
    handleThumbnailData,
    handleThumbnailComplete,
    handleThumbnailBatchComplete,
    handleThumbnailBatchError,
    handlePreviewData,
    forgetPreview,
    setAlbumDownloadState,
    destroy,
    state,
  }
}

function itemCountLabel(count) {
  return `${count} item${count === 1 ? '' : 's'}`
}

export function renderGalleryShell(albumName, albumDescription, items, { totalCount = items.length, progressive = false } = {}) {
  return `
    <section class="gallery-header">
      <div class="gallery-eyebrow">Album</div>
      <div class="gallery-title-row">
        <h2>${escapeHTML(albumName)}</h2>
        <div class="gallery-summary">
          <span>${itemCountLabel(totalCount)}</span>
          <button class="gallery-download-all" type="button" aria-describedby="gallery-download-all-status" aria-busy="false"${totalCount === 0 ? ' disabled' : ''}>Download all</button>
          <span id="gallery-download-all-status" class="gallery-download-all-status" role="status" aria-live="polite">Ready to download album</span>
        </div>
      </div>
      ${albumDescription ? `<p>${escapeHTML(albumDescription)}</p>` : ''}
    </section>
    <section class="gallery-progress${totalCount === 0 ? ' hidden' : ''}" aria-live="polite">
      <div class="gallery-progress-row">
        <span class="gallery-progress-text">0 / ${totalCount} thumbnails</span>
      </div>
      <div class="gallery-progress-track">
        <div class="gallery-progress-fill" style="width: 0%"></div>
      </div>
    </section>
    <section class="gallery-grid">
      ${renderItems(items, 0)}
    </section>
    ${progressive ? `
      <div class="gallery-progressive-controls">
        <button class="gallery-load-more" type="button" aria-busy="false">Load more</button>
        <div class="gallery-sentinel" aria-hidden="true"></div>
      </div>
    ` : ''}
  `
}

function renderItems(items, startIndex) {
  return items.map((item, offset) => {
    const id = escapeHTML(item.id)
    const name = escapeHTML(item.name || 'Untitled asset')
    const isVideo = isVideoItem(item)
    const duration = isVideo ? formatDuration(item.duration) : ''
    const videoAttr = isVideo ? ` data-video='[{"src":"${LIGHTBOX_PLACEHOLDER_SRC}","type":"video/mp4"}]'` : ''
    return `
      <button class="gallery-item" type="button" data-gallery-id="${id}" data-gallery-index="${startIndex + offset}" data-src="${LIGHTBOX_PLACEHOLDER_SRC}" data-download-url="${LIGHTBOX_PLACEHOLDER_SRC}"${videoAttr} aria-label="Open ${name}">
        <img data-thumb-id="${id}" alt="${name}" loading="lazy" decoding="async">
        <span class="gallery-download" role="button" tabindex="0" data-gallery-id="${id}" aria-label="Download ${name}"><svg aria-hidden="true" viewBox="0 0 24 24"><path d="M12 4v11m0 0 4-4m-4 4-4-4M5 19.5h14"/></svg></span>
        ${duration ? `<span class="gallery-duration">${escapeHTML(duration)}</span>` : ''}
      </button>
    `
  }).join('')
}

function createDynamicLightboxItem(item) {
  const name = escapeHTML(item.name || 'Untitled asset')
  const entry = {
    src: LIGHTBOX_PLACEHOLDER_SRC,
    thumb: LIGHTBOX_PLACEHOLDER_SRC,
    alt: name,
    subHtml: `<p>${name}</p>`,
    downloadUrl: 'false',
  }
  if (isVideoItem(item)) {
    entry.poster = LIGHTBOX_PLACEHOLDER_SRC
    entry.video = JSON.stringify([{ src: LIGHTBOX_PLACEHOLDER_SRC, type: 'video/mp4' }])
  }
  return entry
}

function formatDuration(duration) {
  if (duration == null) return ''
  const seconds = Math.max(0, Math.floor(Number(duration)))
  if (!Number.isFinite(seconds)) return ''
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`
}

function escapeHTML(value) {
  return String(value ?? '').replace(/[&<>"']/g, (ch) => HTML_ESCAPES[ch])
}

function cssEscape(value) {
  if (typeof CSS !== 'undefined' && CSS.escape) return CSS.escape(String(value))
  return String(value).replaceAll('\\', '\\\\').replaceAll('"', '\\"')
}
