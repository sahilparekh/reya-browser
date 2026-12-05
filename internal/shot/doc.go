// Package shot takes screenshots through CDP and paints over sensitive
// fields before any image leaves the package.
//
// # Coordinates
//
// All geometry is in CSS pixels. "Page coordinates" are those of the
// top-level document: a point in the visible viewport plus the page's
// scroll offset (the coordinate space of Page.captureScreenshot's clip).
// Quads of elements in cross-site frames are mapped out through each
// frame's owner element (rotations, scaling and zoom included) and cut to
// the frame's viewport. A captured image relates to page coordinates
// through a Mapping: image pixel = (page point − clip origin) × (image size
// ÷ clip size), so the device pixel ratio and any capture scale are taken
// from the image actually returned, never assumed.
//
// # Masking
//
// Capture measures the sensitive areas (Measure), asks the browser for the
// image, measures again, and only if both measurements agree paints every
// area (the convex hull of each quad, grown by a pad, every touched pixel)
// in an opaque colour. If they differ the capture is repeated; after a few
// tries it fails with SCREENSHOT_MASK_FAILED. Two equal measurements do
// not prove the area stood still in between (it may have moved away and
// back), so while a page with sensitive areas is captured the browser's
// own reports of layout shifts and animations are watched as well, and any
// that touch a sensitive area count as motion (see motion.go for what this
// covers and what it cannot). A cross-site frame that cannot
// be measured is covered whole. Any doubt ends in an error, never in an
// image that might show a secret. Sensitive areas are found without running
// page script: DOMSnapshot.captureSnapshot per frame session (open and
// closed shadow roots, same-site frames) for password, one-time-code and
// masked-text inputs, plus caller-flagged nodes measured with
// DOM.getContentQuads.
//
// # What the page can observe
//
// Nothing is injected, no viewport or device metrics are overridden, and
// the page is never scrolled. Viewport captures, and element captures that
// lie in the viewport, have no effect the page can see. Full-page captures
// and element captures outside the viewport use captureBeyondViewport,
// which fires one window "resize" event (innerWidth and innerHeight keep
// their values). Page code that runs on that event runs as usual; a page
// that loops forever in it stalls the capture until Timeout.
//
// # Hidden tabs
//
// A headless browser renders background tabs, and capturing one works. A
// headed browser draws nothing for a tab that is not shown, and the capture
// then waits until it is; HiddenRefuse reports TAB_HIDDEN at once instead,
// and a capture that times out on a hidden tab reports TAB_HIDDEN too.
package shot
