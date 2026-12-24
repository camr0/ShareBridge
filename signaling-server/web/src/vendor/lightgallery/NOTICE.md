# lightGallery

This directory vendors lightGallery 3.0.0 from the npm package `lightgallery`.

Source: https://www.npmjs.com/package/lightgallery/v/3.0.0

License: GPLv3 (`(GPL-3.0-only OR LicenseRef-Commercial)` as declared by the package metadata). `LICENSE` is copied directly from the published npm package (GNU GPLv3).

Vendored files:
- `lightgallery.min.js` is copied from the package browser-global UMD build `lightgallery.min.js`.
- `lightgallery.css` and `lightgallery.css.map` are copied from `css/`, with the CSS `images/loading.gif` asset URL adjusted for this flattened vendor directory.
- `images/loading.gif` is copied from the package assets referenced by the stylesheet.
- Note: lightGallery 3.0.0 removed `fonts/` and switched to inline SVG icons.
