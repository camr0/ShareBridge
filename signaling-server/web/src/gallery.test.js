import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createGalleryController, renderGalleryShell } from './gallery.js'

function fakeRoot() {
  return {
    innerHTML: '',
    children: [],
    appendChild(node) { this.children.push(node) },
    querySelector() { return null },
  }
}

function galleryItems(count) {
  return Array.from({ length: count }, (_, index) => ({
    id: `asset-${index}`,
    name: `photo-${index}.jpg`,
    mimeType: 'image/jpeg',
  }))
}

// What the thumbs channel delivers.
const sendThumb = (controller, index, bytes) =>
  controller.handleThumbnailMessage(new Uint8Array([index >> 8, index & 0xff, ...bytes]))
const endBatch = (controller, { request_id }, type = 'thumbnail_batch_complete') =>
  controller.handleThumbnailMessage(JSON.stringify({ type, request_id }))

// A gallery with a Load more button and a scroll sentinel. accept decides whether
// each batch request can be sent.
function pagedGallery(count, { accept = () => true } = {}) {
  const requests = []
  const appended = []
  const loadMore = { disabled: false, hidden: false, textContent: '', setAttribute() {} }
  const grid = { insertAdjacentHTML: (_position, html) => appended.push(html), addEventListener() {}, removeEventListener() {} }
  const root = fakeRoot()
  let onClick
  let onIntersect
  root.addEventListener = (event, handler) => { if (event === 'click') onClick = handler }
  root.querySelector = (selector) => ({
    '.gallery-grid': grid, '.gallery-load-more': loadMore, '.gallery-sentinel': {},
  })[selector] ?? null
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ galleryItems: galleryItems(count).map(() => ({})), destroy() {} }),
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL() {},
    createIntersectionObserver: (callback) => {
      onIntersect = callback
      return { observe() {}, disconnect() {} }
    },
    onThumbnailBatchRequest: (request) => { requests.push(request); return accept(requests.length) },
  })
  controller.handleThumbnailList({ items: galleryItems(count) })
  return {
    controller, root, loadMore, requests, appended,
    ranges: () => requests.map(({ start, count: size }) => [start, size]),
    click: () => onClick({ preventDefault() {}, target: { closest: (selector) => selector === '.gallery-load-more' ? loadMore : null } }),
    scroll: () => onIntersect([{ isIntersecting: true }]),
  }
}

test('a large album renders and requests only its first 120 thumbnails', () => {
  const { root, ranges } = pagedGallery(2453)
  assert.equal((root.innerHTML.match(/class="gallery-item"/g) || []).length, 120)
  assert.deepEqual(ranges(), [[0, 120]])
})

test('clicking and scrolling load one batch at a time and remember one more', () => {
  const { controller, requests, appended, ranges, click, scroll, loadMore } = pagedGallery(245)
  scroll()
  click()
  assert.deepEqual(ranges(), [[0, 120]])
  endBatch(controller, requests[0])
  assert.deepEqual(ranges(), [[0, 120], [120, 120]])
  assert.equal((appended[0].match(/class="gallery-item"/g) || []).length, 120)
  assert.equal(loadMore.disabled, true)
  endBatch(controller, requests[1])
  assert.equal(requests.length, 2)
  scroll()
  assert.deepEqual(ranges()[2], [240, 5])
})

for (const [name, attempt, expected] of [['first', 1, [[0, 120], [0, 120]]], ['second', 2, [[0, 120], [120, 120], [120, 120]]]]) {
  for (const reason of ['cannot be sent', 'is refused by the agent']) {
    test(`Load more repeats the ${name} batch when it ${reason}`, () => {
      const { controller, requests, ranges, click, loadMore } = pagedGallery(240, {
        accept: (count) => reason !== 'cannot be sent' || count !== attempt,
      })
      if (attempt === 2) {
        endBatch(controller, requests[0])
        click()
      }
      if (reason !== 'cannot be sent') endBatch(controller, requests.at(-1), 'error')
      assert.equal(loadMore.disabled, false)
      click()
      assert.deepEqual(ranges(), expected)
      assert.equal(controller.state.renderedCount, attempt * 120)
    })
  }
}

test('thumbnails missing at the end of their own batch count as unavailable', () => {
  const { controller, requests } = pagedGallery(300)
  sendThumb(controller, 0, [1])
  endBatch(controller, { request_id: 'stale' })
  assert.equal(controller.state.unavailableThumbs, 0)
  endBatch(controller, requests[0])
  assert.equal(controller.state.loadedThumbs, 1)
  assert.equal(controller.state.unavailableThumbs, 119)
  controller.handleThumbnailMessage(new Uint8Array([0xff, 0xff, 1])) // outside the album
  sendThumb(controller, 299, [1]) // needs both index bytes
  assert.equal(controller.state.urls.get('thumb:asset-299'), 'blob:thumb')
})

test('dynamic lightbox contains the complete album and opens a tile by global index', () => {
  let options
  const opened = []
  let clickHandler
  const grid = { addEventListener() {}, removeEventListener() {} }
  const root = fakeRoot()
  root.addEventListener = (event, handler) => { if (event === 'click') clickHandler = handler }
  root.querySelector = (selector) => selector === '.gallery-grid' ? grid : null
  const controller = createGalleryController({
    root,
    lightGallery: (_container, received) => {
      options = received
      return { galleryItems: received.dynamicEl.map((item) => ({ ...item })), openGallery: (index) => opened.push(index), destroy() {} }
    },
    onThumbnailBatchRequest: () => {},
  })
  controller.handleThumbnailList({ items: galleryItems(2453) })

  clickHandler({
    target: {
      closest: (selector) => selector === '[data-gallery-index]'
        ? { dataset: { galleryIndex: '130', galleryId: 'asset-130' } }
        : null,
    },
  })

  assert.equal(options.dynamic, true)
  assert.equal(options.download, false)
  assert.equal(options.dynamicEl.length, 2453)
  assert.deepEqual(opened, [130])
})

test('dynamic lightbox entries use escaped placeholders and the existing video schema', () => {
  let options
  const grid = { addEventListener() {}, removeEventListener() {} }
  const root = fakeRoot()
  root.querySelector = (selector) => selector === '.gallery-grid' ? grid : null
  const controller = createGalleryController({
    root,
    lightGallery: (_container, received) => {
      options = received
      return { galleryItems: received.dynamicEl, destroy() {} }
    },
  })
  controller.handleThumbnailList({ items: [
    { id: 'image-1', name: '<photo & sun>.jpg', mimeType: 'image/jpeg' },
    { id: 'video-1', name: '<clip>.mp4', mimeType: 'video/mp4' },
  ] })

  assert.match(options.dynamicEl[0].src, /^data:image\/gif;base64,/)
  assert.equal(options.dynamicEl[0].thumb, options.dynamicEl[0].src)
  assert.equal(options.dynamicEl[0].alt, '&lt;photo &amp; sun&gt;.jpg')
  assert.equal(options.dynamicEl[0].subHtml, '<p>&lt;photo &amp; sun&gt;.jpg</p>')
  assert.equal(options.dynamicEl[0].downloadUrl, 'false')
  assert.equal(options.dynamicEl[1].poster, options.dynamicEl[1].src)
  assert.deepEqual(JSON.parse(options.dynamicEl[1].video), [
    { src: options.dynamicEl[1].src, type: 'video/mp4' },
  ])
})

test('gallery summary renders Download all immediately after an escaped item count', () => {
  const html = renderGalleryShell('<Summer & Sun>', 'Beach <script>alert(1)</script>', [
    { id: 'asset-1', name: '<photo>.jpg', mimeType: 'image/jpeg' },
  ])

  assert.match(html, /<div class="gallery-summary">\s*<span>1 item<\/span>\s*<button class="gallery-download-all" type="button"[^>]*>Download all<\/button>/)
  assert.match(html, /aria-describedby="gallery-download-all-status"/)
  assert.match(html, /aria-busy="false"/)
  assert.match(html, /<span id="gallery-download-all-status" class="gallery-download-all-status" role="status" aria-live="polite">Ready to download album<\/span>/)
  assert.doesNotMatch(html, /<Summer & Sun>|<script>|<photo>/)
  assert.match(html, /&lt;Summer &amp; Sun&gt;/)
  assert.match(html, /Beach &lt;script&gt;alert\(1\)&lt;\/script&gt;/)
  assert.match(html, /&lt;photo&gt;\.jpg/)
})

test('gallery disables Download all for an empty album', () => {
  const html = renderGalleryShell('Empty', '', [])

  assert.match(html, /<button class="gallery-download-all"[^>]* disabled>Download all<\/button>/)
})

test('gallery Download All click requests the album without opening an item', () => {
  const albumRequests = []
  const previews = []
  const downloads = []
  let clickHandler = null
  const root = fakeRoot()
  root.addEventListener = (event, handler) => {
    if (event === 'click') clickHandler = handler
  }
  createGalleryController({
    root,
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    onAlbumDownloadRequest: () => albumRequests.push('album'),
    onPreviewRequest: (id) => previews.push(id),
    onDownloadRequest: (id) => downloads.push(id),
  })

  let defaultPrevented = false
  let propagationStopped = false
  clickHandler?.({
    preventDefault: () => { defaultPrevented = true },
    stopPropagation: () => { propagationStopped = true },
    target: {
      closest: (selector) => selector === '.gallery-download-all' ? {} : null,
    },
  })

  assert.equal(defaultPrevented, true)
  assert.equal(propagationStopped, true)
  assert.deepEqual(albumRequests, ['album'])
  assert.deepEqual(previews, [])
  assert.deepEqual(downloads, [])
})

test('gallery controller renders and announces album download lifecycle state', () => {
  const fills = {}
  const summary = { textContent: '' }
  const button = {
    style: { setProperty(name, value) { fills[name] = value } },
    textContent: '',
    disabled: false,
    attributes: {},
    setAttribute(name, value) { this.attributes[name] = value },
  }
  const liveStatus = { textContent: '' }
  const root = fakeRoot()
  root.querySelector = (selector) => {
    if (selector === '.gallery-download-all') return button
    if (selector === '.gallery-download-all-status') return liveStatus
    if (selector === '.gallery-summary > span') return summary
    return null
  }
  const controller = createGalleryController({ root })
  controller.handleThumbnailList({ items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }] })

  controller.setAlbumDownloadState({ phase: 'idle' })
  assert.deepEqual({ label: button.textContent, disabled: button.disabled }, { label: 'Download all', disabled: false })
  assert.equal(button.attributes['aria-busy'], 'false')
  assert.equal(liveStatus.textContent, 'Ready to download album')

  controller.setAlbumDownloadState({ phase: 'starting' })
  assert.deepEqual({ label: button.textContent, disabled: button.disabled }, { label: 'Starting…', disabled: true })
  assert.equal(button.attributes['aria-busy'], 'true')
  assert.equal(liveStatus.textContent, 'Starting album download')

  controller.setAlbumDownloadState({ phase: 'downloading', partIndex: 1, partCount: 2 })
  assert.deepEqual({ label: button.textContent, disabled: button.disabled }, { label: 'Downloading 1/2', disabled: true })
  assert.equal(button.attributes['aria-busy'], 'true')
  assert.equal(liveStatus.textContent, 'Downloading album part 1 of 2')

  const detail = '1 GB of ~2 GB · 9.0 MB/s'
  controller.setAlbumDownloadState({ phase: 'downloading', partIndex: 1, partCount: 2, progress: 0.459, detail })
  assert.deepEqual([button.textContent, fills['--progress'], summary.textContent], ['Downloading 1/2 · 45%', '45%', detail])
  controller.setAlbumDownloadState({ phase: 'downloading', partIndex: 1, partCount: 1, progress: 0.459 })
  assert.equal(button.textContent, 'Downloading 45%')

  controller.setAlbumDownloadState({ phase: 'failed' })
  assert.deepEqual({ label: button.textContent, disabled: button.disabled }, { label: 'Retry Download', disabled: false })
  assert.equal(button.attributes['aria-busy'], 'false')
  assert.equal(liveStatus.textContent, 'Album download failed')

  controller.setAlbumDownloadState({ phase: 'complete' })
  assert.deepEqual({ label: button.textContent, disabled: button.disabled }, { label: 'Download Complete', disabled: false })
  assert.equal(button.attributes['aria-busy'], 'false')
  assert.equal(liveStatus.textContent, 'Album download complete')
  assert.deepEqual([fills['--progress'], summary.textContent], ['0%', '1 item'])
})

test('gallery renders thumbnail shells from thumbnail_list', () => {
  const root = fakeRoot()
  const controller = createGalleryController({
    root,
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    sendAssetRequest: () => {},
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    albumDescription: 'Beach',
    items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg', width: 4000, height: 3000, size: 12, duration: null }],
  })

  assert.match(root.innerHTML, /Summer/)
  assert.match(root.innerHTML, /photo.jpg/)
})

test('gallery item clicks do not start an original asset request', () => {
  const sent = []
  const previewed = []
  let clickHandler = null
  const root = fakeRoot()
  root.addEventListener = (event, handler) => {
    if (event === 'click') clickHandler = handler
  }
  const controller = createGalleryController({
    root,
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    onPreviewRequest: (id) => previewed.push(id),
    onDownloadRequest: (id) => sent.push(id),
  })

  controller.handleThumbnailList({ albumName: 'Summer', items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }] })
  clickHandler?.({
    target: {
      closest: (selector) => {
        if (selector === '[data-gallery-id]') return { dataset: { galleryId: 'asset-1' } }
        return null
      },
    },
  })

  assert.deepEqual(sent, [])
  assert.deepEqual(previewed, ['asset-1'])
})

test('gallery item clicks request the active preview and neighboring preloads', () => {
  const previewed = []
  let clickHandler = null
  const root = fakeRoot()
  root.addEventListener = (event, handler) => {
    if (event === 'click') clickHandler = handler
  }
  const controller = createGalleryController({
    root,
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    onPreviewRequest: (id, opts) => previewed.push({ id, priority: opts?.priority }),
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [
      { id: 'asset-1', name: 'one.jpg', mimeType: 'image/jpeg' },
      { id: 'asset-2', name: 'two.jpg', mimeType: 'image/jpeg' },
      { id: 'asset-3', name: 'three.jpg', mimeType: 'image/jpeg' },
    ],
  })
  clickHandler?.({
    target: {
      closest: (selector) => {
        if (selector === '[data-gallery-id]') return { dataset: { galleryId: 'asset-2' } }
        return null
      },
    },
  })

  assert.deepEqual(previewed, [
    { id: 'asset-2', priority: 'active' },
    { id: 'asset-1', priority: 'preload' },
    { id: 'asset-3', priority: 'preload' },
  ])
})

test('gallery download button requests the original without opening preview', () => {
  const downloaded = []
  const previewed = []
  let clickHandler = null
  const root = fakeRoot()
  root.addEventListener = (event, handler) => {
    if (event === 'click') clickHandler = handler
  }
  const controller = createGalleryController({
    root,
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    onPreviewRequest: (id) => previewed.push(id),
    onDownloadRequest: (id) => downloaded.push(id),
  })

  controller.handleThumbnailList({ albumName: 'Summer', items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }] })
  let defaultPrevented = false
  let propagationStopped = false
  clickHandler?.({
    preventDefault: () => { defaultPrevented = true },
    stopPropagation: () => { propagationStopped = true },
    target: {
      closest: (selector) => {
        if (selector === '.gallery-download') return { dataset: { galleryId: 'asset-1' } }
        return null
      },
    },
  })

  assert.equal(defaultPrevented, true)
  assert.equal(propagationStopped, true)
  assert.deepEqual(downloaded, ['asset-1'])
  assert.deepEqual(previewed, [])
})

test('gallery renders lightGallery source attributes on items', () => {
  const root = fakeRoot()
  const controller = createGalleryController({
    root,
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    sendAssetRequest: () => {},
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }],
  })

  assert.match(root.innerHTML, /data-src="data:image\/gif;base64,/)
  assert.match(root.innerHTML, /data-download-url="data:image\/gif;base64,/)
})

test('gallery updates lightGallery source attributes when thumbnail data arrives without refreshing per thumbnail', () => {
  const root = fakeRoot()
  const itemNode = { dataset: {} }
  const imgNode = { src: '' }
  let refreshed = 0
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return {}
    if (selector === '[data-gallery-id="asset-1"]') return itemNode
    if (selector === '[data-thumb-id="asset-1"]') return imgNode
    return null
  }
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh: () => { refreshed += 1 }, destroy() {} }),
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    sendAssetRequest: () => {},
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }],
  })
  sendThumb(controller, 0, [1])

  assert.equal(imgNode.src, 'blob:thumb')
  assert.equal(itemNode.dataset.src, 'blob:thumb')
  assert.equal(itemNode.dataset.downloadUrl, 'blob:thumb')
  assert.equal(refreshed, 0)
})

test('gallery updates dynamic lightGallery items without scheduling a DOM refresh', () => {
  const root = fakeRoot()
  const itemNodes = new Map([
    ['asset-1', { dataset: {} }],
    ['asset-2', { dataset: {} }],
  ])
  const imgNodes = new Map([
    ['asset-1', { src: '' }],
    ['asset-2', { src: '' }],
  ])
  let refreshed = 0
  const galleryItems = [{}, {}]
  const timers = []
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return {}
    const galleryMatch = selector.match(/^\[data-gallery-id="(.+)"\]$/)
    if (galleryMatch) return itemNodes.get(galleryMatch[1]) || null
    const thumbMatch = selector.match(/^\[data-thumb-id="(.+)"\]$/)
    if (thumbMatch) return imgNodes.get(thumbMatch[1]) || null
    return null
  }
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ galleryItems, refresh: () => { refreshed += 1 }, destroy() {} }),
    createObjectURL: () => `blob:thumb-${timers.length}`,
    revokeObjectURL: () => {},
    setRefreshTimeout: (fn, delay) => {
      timers.push({ fn, delay })
      return timers.length
    },
    clearRefreshTimeout: () => {},
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [
      { id: 'asset-1', name: 'one.jpg', mimeType: 'image/jpeg' },
      { id: 'asset-2', name: 'two.jpg', mimeType: 'image/jpeg' },
    ],
  })
  sendThumb(controller, 0, [1])
  sendThumb(controller, 1, [2])

  assert.equal(refreshed, 0)
  assert.equal(timers.length, 0)
  assert.equal(galleryItems[0].src, 'blob:thumb-0')
  assert.equal(galleryItems[1].src, 'blob:thumb-0')
})

test('gallery preview data upgrades the active lightbox image', () => {
  let clickHandler = null
  const root = fakeRoot()
  const itemNode = { dataset: { src: 'blob:thumb' } }
  const activeImage = { src: 'blob:thumb' }
  root.addEventListener = (event, handler) => {
    if (event === 'click') clickHandler = handler
  }
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return {}
    if (selector === '[data-gallery-id="asset-1"]') return itemNode
    return null
  }
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh() {}, destroy() {} }),
    createObjectURL: () => 'blob:preview',
    revokeObjectURL: () => {},
    lightboxRoot: { querySelector: () => activeImage },
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }],
  })
  clickHandler?.({
    target: {
      closest: (selector) => {
        if (selector === '[data-gallery-id]') return { dataset: { galleryId: 'asset-1' } }
        return null
      },
    },
  })
  controller.handlePreviewData('asset-1', new Uint8Array([1, 2, 3]), 'image/jpeg')

  assert.equal(itemNode.dataset.src, 'blob:preview')
  assert.equal(activeImage.src, 'blob:preview')
})

test('gallery rebuilds a video player when lightGallery replaced the slide with an error', () => {
  const root = fakeRoot()
  const galleryItem = { dataset: {} }
  const currentSlide = {
    innerHTML: '<span class="lg-error-msg">Oops... Failed to load content...</span>',
    children: [],
    appendChild(node) { this.children.push(node) },
  }
  const createElement = (tagName) => ({
    tagName: tagName.toUpperCase(),
    className: '',
    children: [],
    style: {},
    appendChild(node) { this.children.push(node) },
    querySelector(selector) {
      return selector === 'video.lg-video'
        ? this.children.find((node) => node.tagName === 'VIDEO') || null
        : null
    },
    setAttribute() {},
  })

  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return {}
    if (selector === '[data-gallery-id="video-1"]') return galleryItem
    return null
  }

  const controller = createGalleryController({
    root,
    lightGallery: () => ({ galleryItems: [{}], refresh() {}, destroy() {} }),
    revokeObjectURL: () => {},
    lightboxRoot: {
      querySelector(selector) {
        if (selector === '.lg-current .lg-img-wrap') return null
        if (selector === '.lg-current') return currentSlide
        return null
      },
      createElement,
    },
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'video-1', name: 'clip.mp4', mimeType: 'video/mp4' }],
  })
  controller.state.activePreviewID = 'video-1'
  controller.handlePreviewData('video-1', new Uint8Array(0), 'video/mp4')

  const wrapper = currentSlide.children[0]
  assert.equal(wrapper?.className, 'lg-img-wrap')
  assert.equal(wrapper?.children[0]?.className, 'lg-object lg-video')
  assert.match(wrapper?.children[0]?.src, /^\/media\/video-1\?play=\d+$/)
})

test('gallery does not mount a video into a different current slide during navigation', () => {
  const root = fakeRoot()
  const galleryItem = { dataset: {} }
  const imageNode = { tagName: 'IMG' }
  const wrapper = {
    children: [imageNode],
    style: {},
    querySelector: () => null,
    appendChild(node) { this.children.push(node) },
    set innerHTML(value) {
      if (value === '') this.children = []
    },
  }
  const currentSlide = {
    id: 'lg-item-1-1',
    dataset: { index: '1' },
    querySelector(selector) {
      return selector === '.lg-img-wrap' ? wrapper : null
    },
  }
  const createElement = (tagName) => ({
    tagName: tagName.toUpperCase(),
    className: '',
    style: {},
    setAttribute() {},
  })

  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return {}
    if (selector === '[data-gallery-id="video-1"]') return galleryItem
    return null
  }

  const controller = createGalleryController({
    root,
    lightGallery: () => ({ galleryItems: [{}, {}], refresh() {}, destroy() {} }),
    revokeObjectURL: () => {},
    lightboxRoot: {
      querySelector(selector) {
        if (selector === '.lg-current .lg-img-wrap') return wrapper
        if (selector === '.lg-current') return currentSlide
        return null
      },
      createElement,
    },
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [
      { id: 'video-1', name: 'clip.mp4', mimeType: 'video/mp4' },
      { id: 'image-1', name: 'photo.jpg', mimeType: 'image/jpeg' },
    ],
  })
  controller.state.activePreviewID = 'video-1'
  controller.handlePreviewData('video-1', new Uint8Array(0), 'video/mp4')

  assert.deepEqual(wrapper.children, [imageNode])
})

test('gallery gives each rebuilt video element a fresh playback URL', () => {
  const root = fakeRoot()
  const galleryItem = { dataset: {} }
  let slideHandler = null
  let wrapper = makeVideoWrapper()
  const currentSlide = {
    id: 'lg-item-1-0',
    querySelector(selector) {
      return selector === '.lg-img-wrap' ? wrapper : null
    },
  }
  const grid = {
    addEventListener(event, handler) {
      if (event === 'lgAfterSlide') slideHandler = handler
    },
    removeEventListener() {},
  }
  const createElement = (tagName) => ({
    tagName: tagName.toUpperCase(),
    className: '',
    dataset: {},
    style: {},
    setAttribute() {},
  })

  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return grid
    if (selector === '[data-gallery-id="video-1"]') return galleryItem
    return null
  }

  const controller = createGalleryController({
    root,
    lightGallery: () => ({ galleryItems: [{}], refresh() {}, destroy() {} }),
    revokeObjectURL: () => {},
    lightboxRoot: {
      querySelector(selector) {
        if (selector === '.lg-current .lg-img-wrap') return wrapper
        if (selector === '.lg-current') return currentSlide
        return null
      },
      createElement,
    },
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'video-1', name: 'clip.mp4', mimeType: 'video/mp4' }],
  })
  controller.state.activePreviewID = 'video-1'
  controller.handlePreviewData('video-1', new Uint8Array(0), 'video/mp4')
  const firstURL = wrapper.children[0].src

  wrapper = makeVideoWrapper()
  slideHandler?.({ detail: { index: 0 } })
  const secondURL = wrapper.children[0].src

  assert.match(firstURL, /^\/media\/video-1/)
  assert.match(secondURL, /^\/media\/video-1/)
  assert.notEqual(secondURL, firstURL)
})

test('a video opened before its stream is ready autoplays once the source arrives', () => {
  const root = fakeRoot()
  const wrapper = makeVideoWrapper()
  let slideHandler = null
  const grid = {
    addEventListener(event, handler) {
      if (event === 'lgAfterSlide') slideHandler = handler
    },
    removeEventListener() {},
  }
  root.querySelector = (selector) => selector === '.gallery-grid' ? grid : null
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ galleryItems: [{}], refresh() {}, destroy() {} }),
    lightboxRoot: {
      querySelector: (selector) => selector === '.lg-current .lg-img-wrap' ? wrapper : null,
      createElement: (tagName) => ({ tagName: tagName.toUpperCase(), style: {}, setAttribute() {} }),
    },
  })
  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'video-1', name: 'clip.mp4', mimeType: 'video/mp4' }],
  })

  slideHandler({ detail: { index: 0 } })
  const video = wrapper.children[0]
  assert.equal(video.src, undefined)

  controller.handlePreviewData('video-1', new Uint8Array(0), 'video/mp4')
  assert.equal(wrapper.children[0], video)
  assert.match(video.src, /^\/media\/video-1/)
  assert.equal(video.autoplay, true)
})

test('closing a video invalidates its cached preview so reopening requests a fresh stream', () => {
  const previewed = []
  const closed = []
  let clickHandler = null
  let closeHandler = null
  const root = fakeRoot()
  const grid = {
    addEventListener(event, handler) {
      if (event === 'lgAfterClose') closeHandler = handler
    },
    removeEventListener() {},
  }
  root.addEventListener = (event, handler) => {
    if (event === 'click') clickHandler = handler
  }
  root.querySelector = (selector) => selector === '.gallery-grid' ? grid : null

  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh() {}, destroy() {} }),
    revokeObjectURL: () => {},
    onPreviewRequest: (id) => previewed.push(id),
    onPreviewClose: (id) => closed.push(id),
  })
  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'video-1', name: 'clip.mp4', mimeType: 'video/mp4' }],
  })
  controller.state.activePreviewID = 'video-1'
  controller.state.urls.set('preview:video-1', '/media/video-1')

  closeHandler?.()
  clickHandler?.({
    target: {
      closest: (selector) => selector === '[data-gallery-id]'
        ? { dataset: { galleryId: 'video-1' } }
        : null,
    },
  })

  assert.deepEqual(closed, ['video-1'])
  assert.deepEqual(previewed, ['video-1'])
})

test('swiping away from a video closes it, even back to a photo that needs no request', () => {
  const events = []
  let slide = null
  const root = fakeRoot()
  const grid = {
    addEventListener(event, handler) { if (event === 'lgBeforeSlide') slide = (index) => handler({ detail: { index } }) },
    removeEventListener() {},
  }
  root.querySelector = (selector) => selector === '.gallery-grid' ? grid : null
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh() {}, destroy() {} }),
    revokeObjectURL: () => {},
    onPreviewRequest: (id) => events.push(`request ${id}`),
    onPreviewClose: (id) => events.push(`close ${id}`),
  })
  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'photo', name: 'a.jpg', mimeType: 'image/jpeg' }, { id: 'video', name: 'b.mp4', mimeType: 'video/mp4' }],
  })

  for (const index of [0, 1, 0, 1]) slide(index)

  assert.deepEqual(events, ['request photo', 'request video', 'close video', 'request video'])
})

function makeVideoWrapper() {
  return {
    children: [],
    style: {},
    querySelector(selector) {
      return selector === 'video.lg-video'
        ? this.children.find((node) => node.tagName === 'VIDEO') || null
        : null
    },
    appendChild(node) { this.children.push(node) },
    set innerHTML(value) {
      if (value === '') this.children = []
    },
  }
}

test('gallery requests active and neighboring previews when lightGallery slide changes', () => {
  const previewed = []
  let slideHandler = null
  const root = fakeRoot()
  const grid = {
    addEventListener(event, handler) {
      if (event === 'lgAfterSlide') slideHandler = handler
    },
    removeEventListener() {},
  }
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return grid
    return null
  }
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh() {}, destroy() {} }),
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    onPreviewRequest: (id, opts) => previewed.push({ id, priority: opts?.priority }),
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [
      { id: 'asset-1', name: 'one.jpg', mimeType: 'image/jpeg' },
      { id: 'asset-2', name: 'two.jpg', mimeType: 'image/jpeg' },
      { id: 'asset-3', name: 'three.jpg', mimeType: 'image/jpeg' },
    ],
  })
  slideHandler?.({ detail: { index: 1 } })

  assert.deepEqual(previewed, [
    { id: 'asset-2', priority: 'active' },
    { id: 'asset-1', priority: 'preload' },
    { id: 'asset-3', priority: 'preload' },
  ])
  assert.equal(controller.state.activePreviewID, 'asset-2')
})

test('gallery pauses every outgoing video before slide navigation', () => {
  let beforeSlideHandler = null
  const pauseCounts = [0, 0]
  const videos = pauseCounts.map((_, index) => ({
    currentTime: 12 + index,
    pause() { pauseCounts[index] += 1 },
  }))
  const root = fakeRoot()
  const grid = {
    addEventListener(event, handler) {
      if (event === 'lgBeforeSlide') beforeSlideHandler = handler
    },
    removeEventListener() {},
  }
  root.querySelector = (selector) => selector === '.gallery-grid' ? grid : null
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh() {}, destroy() {} }),
    lightboxRoot: {
      querySelectorAll(selector) {
        return selector === '.lg-current video' ? videos : []
      },
    },
  })

  controller.handleThumbnailList({
    items: [
      { id: 'video-1', mimeType: 'video/mp4' },
      { id: 'image-1', mimeType: 'image/jpeg' },
    ],
  })
  beforeSlideHandler?.({ detail: { index: 1 } })

  assert.deepEqual(pauseCounts, [1, 1])
  assert.deepEqual(videos.map((video) => video.currentTime), [12, 13])
})

test('gallery pauses every outgoing video before close', () => {
  let beforeCloseHandler = null
  const pauseCounts = [0, 0]
  const videos = pauseCounts.map((_, index) => ({
    currentTime: 30 + index,
    pause() { pauseCounts[index] += 1 },
  }))
  const root = fakeRoot()
  const grid = {
    addEventListener(event, handler) {
      if (event === 'lgBeforeClose') beforeCloseHandler = handler
    },
    removeEventListener() {},
  }
  root.querySelector = (selector) => selector === '.gallery-grid' ? grid : null
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh() {}, destroy() {} }),
    lightboxRoot: {
      querySelectorAll(selector) {
        return selector === '.lg-current video' ? videos : []
      },
    },
  })

  controller.handleThumbnailList({
    items: [{ id: 'video-1', mimeType: 'video/mp4' }],
  })
  beforeCloseHandler?.()

  assert.equal(typeof beforeCloseHandler, 'function')
  assert.deepEqual(pauseCounts, [1, 1])
  assert.deepEqual(videos.map((video) => video.currentTime), [30, 31])
})

test('gallery starts preview work before slide transition completes without duplicate after-slide requests', () => {
  const previewed = []
  let beforeSlideHandler = null
  let afterSlideHandler = null
  const root = fakeRoot()
  const grid = {
    addEventListener(event, handler) {
      if (event === 'lgBeforeSlide') beforeSlideHandler = handler
      if (event === 'lgAfterSlide') afterSlideHandler = handler
    },
    removeEventListener() {},
  }
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return grid
    return null
  }
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh() {}, destroy() {} }),
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    onPreviewRequest: (id, opts) => previewed.push({ id, priority: opts?.priority }),
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [
      { id: 'asset-1', name: 'one.jpg', mimeType: 'image/jpeg' },
      { id: 'asset-2', name: 'two.jpg', mimeType: 'image/jpeg' },
      { id: 'asset-3', name: 'three.jpg', mimeType: 'image/jpeg' },
    ],
  })
  assert.equal(typeof beforeSlideHandler, 'function')
  assert.equal(typeof afterSlideHandler, 'function')

  beforeSlideHandler({ detail: { index: 1 } })
  assert.deepEqual(previewed, [
    { id: 'asset-2', priority: 'active' },
    { id: 'asset-1', priority: 'preload' },
    { id: 'asset-3', priority: 'preload' },
  ])

  afterSlideHandler({ detail: { index: 1 } })

  assert.deepEqual(previewed, [
    { id: 'asset-2', priority: 'active' },
    { id: 'asset-1', priority: 'preload' },
    { id: 'asset-3', priority: 'preload' },
  ])
  assert.equal(controller.state.activePreviewID, 'asset-2')
})

test('gallery uses an already preloaded preview when swiping to that slide', () => {
  const previewed = []
  let slideHandler = null
  let nextUrl = 1
  const root = fakeRoot()
  const activeImage = { src: 'blob:thumb-2' }
  const itemNodes = new Map([
    ['asset-1', { dataset: { src: 'blob:thumb-1' } }],
    ['asset-2', { dataset: { src: 'blob:thumb-2' } }],
  ])
  const grid = {
    addEventListener(event, handler) {
      if (event === 'lgAfterSlide') slideHandler = handler
    },
    removeEventListener() {},
  }
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return grid
    const galleryMatch = selector.match(/^\[data-gallery-id="(.+)"\]$/)
    if (galleryMatch) return itemNodes.get(galleryMatch[1]) || null
    return null
  }
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh() {}, destroy() {} }),
    createObjectURL: () => `blob:preview-${nextUrl++}`,
    revokeObjectURL: () => {},
    lightboxRoot: {
      querySelector(selector) {
        if (selector === '.lg-current .lg-object') return activeImage
        return null
      },
    },
    onPreviewRequest: (id, opts) => previewed.push({ id, priority: opts?.priority }),
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [
      { id: 'asset-1', name: 'one.jpg', mimeType: 'image/jpeg' },
      { id: 'asset-2', name: 'two.jpg', mimeType: 'image/jpeg' },
    ],
  })
  controller.handlePreviewData('asset-2', new Uint8Array([2]), 'image/jpeg')

  assert.equal(activeImage.src, 'blob:thumb-2')

  slideHandler?.({ detail: { index: 1 } })

  assert.equal(activeImage.src, 'blob:preview-1')
  assert.deepEqual(previewed, [
    { id: 'asset-1', priority: 'preload' },
  ])
  assert.equal(controller.state.activePreviewID, 'asset-2')
})

test('gallery preview data upgrades rendered neighboring lightbox slide images', () => {
  let nextUrl = 1
  const root = fakeRoot()
  const itemNodes = new Map([
    ['asset-1', { dataset: { src: 'blob:thumb-1' } }],
    ['asset-2', { dataset: { src: 'blob:thumb-2' } }],
  ])
  const neighborImage = { src: 'blob:thumb-2' }
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return {}
    const galleryMatch = selector.match(/^\[data-gallery-id="(.+)"\]$/)
    if (galleryMatch) return itemNodes.get(galleryMatch[1]) || null
    return null
  }
  const lightbox = {
    galleryItems: [
      { src: 'blob:thumb-1', downloadUrl: 'blob:thumb-1' },
      { src: 'blob:thumb-2', downloadUrl: 'blob:thumb-2' },
    ],
    refresh() {},
    destroy() {},
  }
  const controller = createGalleryController({
    root,
    lightGallery: () => lightbox,
    createObjectURL: () => `blob:preview-${nextUrl++}`,
    revokeObjectURL: () => {},
    lightboxRoot: {
      querySelector(selector) {
        if (selector === '.lg-current .lg-object') return null
        return null
      },
      querySelectorAll(selector) {
        if (selector === '.lg-object[data-index="1"]') return [neighborImage]
        return []
      },
    },
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [
      { id: 'asset-1', name: 'one.jpg', mimeType: 'image/jpeg' },
      { id: 'asset-2', name: 'two.jpg', mimeType: 'image/jpeg' },
    ],
  })
  controller.handlePreviewData('asset-2', new Uint8Array([2]), 'image/jpeg')

  assert.equal(neighborImage.src, 'blob:preview-1')
  assert.equal(lightbox.galleryItems[1].src, 'blob:preview-1')
  assert.equal(lightbox.galleryItems[1].downloadUrl, 'false')
})

test('gallery adds a lightbox download button for the active asset', () => {
  const downloaded = []
  let clickHandler = null
  const root = fakeRoot()
  root.addEventListener = (event, handler) => {
    if (event === 'click') clickHandler = handler
  }
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return {}
    return null
  }
  const toolbar = {
    children: [],
    querySelector() { return null },
    appendChild(node) { this.children.push(node) },
  }
  const lightboxRoot = {
    querySelector(selector) {
      if (selector === '.lg-toolbar') return toolbar
      return null
    },
    createElement(tagName) {
      return {
        tagName,
        className: '',
        textContent: '',
        title: '',
        type: '',
        setAttribute(name, value) { this[name] = value },
        addEventListener(event, handler) {
          if (event === 'click') this.click = handler
        },
      }
    },
  }
  const controller = createGalleryController({
    root,
    lightGallery: () => ({ refresh() {}, destroy() {} }),
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    lightboxRoot,
    onDownloadRequest: (id) => downloaded.push(id),
  })

  controller.handleThumbnailList({ albumName: 'Summer', items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }] })
  clickHandler?.({
    target: {
      closest: (selector) => {
        if (selector === '[data-gallery-id]') return { dataset: { galleryId: 'asset-1' } }
        return null
      },
    },
  })
  toolbar.children[0].click({ preventDefault() {} })

  assert.equal(toolbar.children[0].className, 'lg-icon lg-download lg-icon-custom sharebridge-lightbox-download')
  assert.equal(toolbar.children[0].textContent, '')
  assert.match(toolbar.children[0].innerHTML, /class="lg-ci lg-ci-download"/)
  assert.match(toolbar.children[0].innerHTML, /<svg\b/)
  assert.equal(toolbar.children[0]['aria-label'], 'Download')
  assert.deepEqual(downloaded, ['asset-1'])
})

test('gallery renders thumbnails with browser rendering hints', () => {
  const root = fakeRoot()
  const controller = createGalleryController({
    root,
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    sendAssetRequest: () => {},
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }],
  })

  assert.match(root.innerHTML, /loading="lazy"/)
  assert.match(root.innerHTML, /decoding="async"/)
})

test('thumbnail progress counts loaded and unavailable images and then goes away', () => {
  const root = fakeRoot()
  const parts = {
    '.gallery-progress-text': { textContent: '' },
    '.gallery-progress-fill': { style: {} },
    '.gallery-progress': { classList: { hidden: false, add() { this.hidden = true }, remove() { this.hidden = false } } },
  }
  root.querySelector = (selector) => parts[selector] ?? null
  let request
  const controller = createGalleryController({
    root, createObjectURL: () => 'blob:thumb', revokeObjectURL() {}, onThumbnailBatchRequest: (sent) => { request = sent; return true },
  })
  const shown = () => [
    parts['.gallery-progress-text'].textContent, parts['.gallery-progress-fill'].style.width, parts['.gallery-progress'].classList.hidden,
  ]
  controller.handleThumbnailList({ items: galleryItems(2) })
  assert.deepEqual(shown(), ['2 requested · 0 loaded · 0 unavailable · 2 total', '0%', false])
  sendThumb(controller, 1, [1])
  sendThumb(controller, 1, [2])
  assert.deepEqual(shown(), ['2 requested · 1 loaded · 0 unavailable · 2 total', '50%', false])
  endBatch(controller, request)
  assert.deepEqual(shown(), ['2 requested · 1 loaded · 1 unavailable · 2 total', '100%', true])
})

test('gallery initializes lightGallery when available', () => {
  let initialized = false
  let options = null
  const root = fakeRoot()
  root.querySelector = () => ({})
  const controller = createGalleryController({
    root,
    lightGallery: (_grid, receivedOptions) => {
      initialized = true
      options = receivedOptions
      return { destroy() {} }
    },
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    sendAssetRequest: () => {},
  })

  controller.handleThumbnailList({ albumName: 'Summer', items: [] })

  assert.equal(initialized, true)
  assert.equal(options.download, false)
})

test('gallery destroys lightGallery before rerendering and destroying', () => {
  const destroyed = []
  let nextLightbox = 1
  const root = fakeRoot()
  root.querySelector = () => ({})
  const controller = createGalleryController({
    root,
    lightGallery: () => {
      const id = nextLightbox++
      return { destroy: () => destroyed.push(id) }
    },
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    sendAssetRequest: () => {},
  })

  controller.handleThumbnailList({ albumName: 'Summer', items: [] })
  controller.handleThumbnailList({ albumName: 'Winter', items: [] })
  controller.destroy()

  assert.deepEqual(destroyed, [1, 2])
})

test('gallery teardown destroys the lightbox and observer before clearing timers and revoking owned URLs', () => {
  const events = []
  let nextURL = 1
  const grid = { addEventListener() {}, removeEventListener() {} }
  const sentinel = {}
  const root = fakeRoot()
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return grid
    if (selector === '.gallery-sentinel') return sentinel
    return null
  }
  const controller = createGalleryController({
    root,
    lightGallery: (_grid, options) => ({
      galleryItems: options.dynamicEl.map((item) => ({ ...item })),
      destroy: () => events.push('destroy-lightbox'),
    }),
    createIntersectionObserver: () => ({ observe() {}, disconnect: () => events.push('disconnect-observer') }),
    createObjectURL: () => `blob:${nextURL++}`,
    revokeObjectURL: (url) => events.push(`revoke:${url}`),
    clearRefreshTimeout: () => events.push('clear-timer'),
    onThumbnailBatchRequest: () => {},
  })
  controller.handleThumbnailList({ items: galleryItems(2) })
  sendThumb(controller, 0, [1])
  controller.handlePreviewData('asset-0', new Uint8Array([2]), 'image/jpeg')
  controller.state.refreshTimer = 99
  events.length = 0

  controller.handleThumbnailList({ items: galleryItems(1) })

  assert.deepEqual(events, [
    'destroy-lightbox',
    'clear-timer',
    'disconnect-observer',
    'revoke:blob:1',
    'revoke:blob:2',
  ])
})

test('preview upgrades preserve the grid thumbnail and use separate URL ownership keys', () => {
  const img = { src: '' }
  const grid = { addEventListener() {}, removeEventListener() {} }
  const root = fakeRoot()
  root.querySelector = (selector) => {
    if (selector === '.gallery-grid') return grid
    if (selector === '[data-thumb-id="asset-0"]') return img
    return null
  }
  let nextURL = 1
  const lightbox = { galleryItems: [{}], destroy() {} }
  const controller = createGalleryController({
    root,
    lightGallery: () => lightbox,
    createObjectURL: () => `blob:${nextURL++}`,
    revokeObjectURL: () => {},
  })
  controller.handleThumbnailList({ items: galleryItems(1) })
  sendThumb(controller, 0, [1])
  controller.handlePreviewData('asset-0', new Uint8Array([2]), 'image/jpeg')

  assert.equal(img.src, 'blob:1')
  assert.equal(controller.state.urls.get('thumb:asset-0'), 'blob:1')
  assert.equal(controller.state.urls.get('preview:asset-0'), 'blob:2')
  assert.equal(lightbox.galleryItems[0].src, 'blob:2')
})

test('a new thumbnail list resets the active preview and thumbnail state', () => {
  const controller = createGalleryController({
    root: fakeRoot(),
    onThumbnailBatchRequest: () => {},
  })
  controller.handleThumbnailList({ items: galleryItems(2) })
  controller.state.activePreviewID = 'asset-0'
  controller.state._lastVideoID = 'asset-0'
  controller.state.unavailableIndices.add(0)
  controller.state.pendingExpansion = true

  controller.handleThumbnailList({ items: [{ id: 'new-1', mimeType: 'image/jpeg' }] })

  assert.equal(controller.state.activePreviewID, '')
  assert.equal(controller.state._lastVideoID, '')
  assert.equal(controller.state.pendingExpansion, false)
  assert.deepEqual([...controller.state.unavailableIndices], [])

  controller.state.pendingExpansion = true
  controller.destroy()
  assert.equal(controller.state.pendingExpansion, false)
})

test('gallery revokes a previous thumbnail URL when replacing it', () => {
  const revoked = []
  const controller = createGalleryController({
    root: fakeRoot(),
    createObjectURL: () => `blob:thumb-${controller.state.urls.size + 1}`,
    revokeObjectURL: (url) => revoked.push(url),
    sendAssetRequest: () => {},
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }],
  })
  sendThumb(controller, 0, [1])
  sendThumb(controller, 0, [2])

  assert.deepEqual(revoked, ['blob:thumb-1'])
})

test('gallery revokes thumbnail URLs when rerendering and destroying', () => {
  const revoked = []
  let nextUrl = 1
  const controller = createGalleryController({
    root: fakeRoot(),
    createObjectURL: () => `blob:thumb-${nextUrl++}`,
    revokeObjectURL: (url) => revoked.push(url),
    sendAssetRequest: () => {},
  })

  controller.handleThumbnailList({
    albumName: 'Summer',
    items: [{ id: 'asset-1', name: 'photo.jpg', mimeType: 'image/jpeg' }],
  })
  sendThumb(controller, 0, [1])
  controller.handleThumbnailList({
    albumName: 'Winter',
    items: [{ id: 'asset-2', name: 'snow.jpg', mimeType: 'image/jpeg' }],
  })

  assert.deepEqual(revoked, ['blob:thumb-1'])

  sendThumb(controller, 0, [2])
  controller.destroy()

  assert.deepEqual(revoked, ['blob:thumb-1', 'blob:thumb-2'])
})

test('gallery escapes labels and renders video duration badges', () => {
  const root = fakeRoot()
  const controller = createGalleryController({
    root,
    createObjectURL: () => 'blob:thumb',
    revokeObjectURL: () => {},
    sendAssetRequest: () => {},
  })

  controller.handleThumbnailList({
    albumName: '<Summer>',
    albumDescription: 'Beach & "sun"',
    items: [{ id: 'asset-1', name: '<clip>.mp4', mimeType: 'video/mp4', duration: 62 }],
  })

  assert.match(root.innerHTML, /&lt;Summer&gt;/)
  assert.match(root.innerHTML, /Beach &amp; &quot;sun&quot;/)
  assert.match(root.innerHTML, /&lt;clip&gt;.mp4/)
  assert.match(root.innerHTML, /1:02/)
})

test('lightbox disables closeOnTap, shows close icon on mobile, and locks background scroll while open', () => {
  const listeners = new Map()
  const grid = {
    addEventListener(type, fn) { listeners.set(type, fn) },
    removeEventListener(type) { listeners.delete(type) },
  }
  const root = fakeRoot()
  root.querySelector = (selector) => (selector === '.gallery-grid' ? grid : null)
  const classes = new Set()
  const body = {
    style: {},
    classList: {
      add(name) { classes.add(name) },
      remove(name) { classes.delete(name) },
    },
  }
  let capturedOptions = null
  const scrollCalls = []
  const prevWindow = globalThis.window
  globalThis.window = { scrollY: 420, scrollTo(x, y) { scrollCalls.push([x, y]) } }
  try {
    const controller = createGalleryController({
      root,
      lightboxRoot: { body, querySelector: () => null, querySelectorAll: () => [] },
      lightGallery: (_el, options) => {
        capturedOptions = options
        return { destroy() {} }
      },
    })
    controller.handleThumbnailList({ items: galleryItems(1) })

    assert.equal(capturedOptions.closeOnTap, false)
    assert.equal(capturedOptions.resetScrollPosition, false)
    assert.equal(capturedOptions.mobileSettings.showCloseIcon, true)

    listeners.get('lgBeforeOpen')()
    assert.equal(body.style.position, 'fixed')
    assert.equal(body.style.top, '-420px')
    assert.equal(classes.has('lg-scroll-lock'), true)

    listeners.get('lgAfterClose')()
    assert.equal(body.style.position, '')
    assert.equal(body.style.top, '')
    assert.equal(classes.has('lg-scroll-lock'), false)
    assert.deepEqual(scrollCalls, [[0, 420]])
  } finally {
    globalThis.window = prevWindow
  }
})
