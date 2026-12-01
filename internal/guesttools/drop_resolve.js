ObjC.import('Cocoa')
ObjC.import('CoreGraphics')
ObjC.import('Foundation')

const share = 'share\tReimsShare\t'

function contains(r, x, y) {
    return x >= r.X && x < r.X + r.Width && y >= r.Y && y < r.Y + r.Height
}

function globalRect(frame, mainH) {
    return {X: frame.origin.x, Y: mainH - frame.origin.y - frame.size.height,
            Width: frame.size.width, Height: frame.size.height}
}

function directory(kind, path) {
    const fm = $.NSFileManager.defaultManager
    const isDir = Ref()
    if (!path || /[\t\r\n]/.test(path) || !fm.fileExistsAtPathIsDirectory(path, isDir) ||
        !isDir[0] || !fm.isWritableFileAtPath(path)) return share

    const canonical = p => $(p).stringByResolvingSymlinksInPath.js
    const dest = canonical(path)
    const home = $.NSHomeDirectory().js
    for (const suffix of ['/ReimsShare', '/ReimsShareMount', '/Desktop/ReimsShare']) {
        const root = canonical(home + suffix)
        if (dest === root || dest.startsWith(root + '/')) return share
    }
    const label = kind === 'desktop' ? 'Desktop' : $(path).lastPathComponent.js.replace(/[\t\r\n]/g, '')
    return [kind, label || path, path].join('\t')
}

function resolve(args) {
    const [index, nx, ny] = args.slice(0, 3).map(v => v.trim() ? Number(v) : NaN)
    if (args[3] !== 'true' || !Number.isInteger(index) || index < 0 ||
        !Number.isFinite(nx) || !Number.isFinite(ny)) return share

    const screens = $.NSScreen.screens
    if (!screens.count) return share
    const mainH = screens.objectAtIndex(0).frame.size.height
    const screen = screens.objectAtIndex(index < screens.count ? index : 0)
    const frame = globalRect(screen.frame, mainH)
    const clamp = n => Math.max(0, Math.min(1, n))
    const x = frame.X + clamp(nx) * frame.Width
    const y = frame.Y + clamp(ny) * frame.Height
    const options = $.kCGWindowListOptionOnScreenOnly | $.kCGWindowListExcludeDesktopElements
    const rawList = $.CGWindowListCopyWindowInfo(options, 0)
    const windows = rawList ? (ObjC.deepUnwrap(ObjC.castRefToObject(rawList)) || []) : []
    const top = windows.find(w => w && w.kCGWindowBounds &&
        w.kCGWindowLayer === 0 && w.kCGWindowAlpha > 0.01 &&
        w.kCGWindowOwnerName !== 'Window Server' && w.kCGWindowBounds.Width > 1 &&
        w.kCGWindowBounds.Height > 1 && contains(w.kCGWindowBounds, x, y))
    if (!top) {
        return contains(globalRect(screen.visibleFrame, mainH), x, y)
            ? directory('desktop', $.NSHomeDirectory().js + '/Desktop') : share
    }
    const ownerApp = top.kCGWindowOwnerPID ? $.NSRunningApplication.runningApplicationWithProcessIdentifier(top.kCGWindowOwnerPID) : null
    const bundleId = ownerApp && ownerApp.bundleIdentifier ? ownerApp.bundleIdentifier.js : ''
    if (bundleId !== 'com.apple.finder') return share
    try {
        const finder = Application('com.apple.finder').windows()
        const b = top.kCGWindowBounds
        const matched = finder.find(w => w.id() === top.kCGWindowNumber) || finder.find(w => {
            const r = w.bounds()
            return Math.abs(r.x - b.X) <= 4 && Math.abs(r.y - b.Y) <= 4 &&
                Math.abs(r.width - b.Width) <= 4 && Math.abs(r.height - b.Height) <= 4
        })
        if (!matched) return share
        const rawUrl = matched.target().url()
        if (!rawUrl) return share
        const url = $.NSURL.URLWithString(rawUrl)
        return (url && url.isFileURL) ? directory('finder_window', url.path.js) : share
    } catch (e) {
        return share
    }
}

function run(argv) {
    const [mode, ...args] = argv
    if (mode === 'resolve') {
        try { return resolve(args) } catch (e) { return share }
    }
    if (mode === 'parse-event') {
        const event = JSON.parse($.NSString.stringWithContentsOfFileEncodingError(
            args[0], $.NSUTF8StringEncoding, null).js)
        if (!/^[A-Za-z0-9_-]+$/.test(event.drop_id) || typeof event.drop_id !== 'string')
            throw Error('Invalid drop ID')
        const header = [event.drop_id, Number(event.display_index), Number(event.norm_x),
            Number(event.norm_y), event.in_image === true].join('\t')
        const safePath = n =>
            typeof n === 'string' && !/[\\\n\r\0\t]/.test(n) &&
            n.split('/').every(segment => segment && segment !== '.' && segment !== '..')
        if (!Array.isArray(event.items) || !event.items.every(safePath))
            throw Error('Invalid drop item')
        const targets = Array.isArray(event.target_paths) && event.target_paths.length === event.items.length
            ? event.target_paths : event.items
        if (!targets.every(safePath)) throw Error('Invalid drop target path')
        return [header].concat(event.items.map((src, i) => src + '\t' + targets[i])).join('\n')
    }
    if (mode === 'encode-ack') {
        const [drop_id, status, target_kind, label, error, ...names] = args
        return JSON.stringify({drop_id, status, target_kind, target_label: label || undefined,
            error: error || undefined, placed_names: names.length ? names : undefined})
    }
    throw Error('Unknown drop command')
}
