const { pkg, name, website } = globalThis.__miruExt ?? {}; // set by the host

const __parseBody = (body) => {
  try {
    return JSON.parse(body);
  } catch (e) {
    return body;
  }
};
// Miru-Url header overrides base; the caller's options are never modified
const __request = async (base, url, options) => {
  options = options || {};
  const { "Miru-Url": miruUrl, ...headers } = options.headers || {};
  return __parseBody(await jsRequest((miruUrl || base) + url, { ...options, headers, method: options.method || "get" }));
};
const __rawRequest = async (url, options) => {
  options = options || {};
  return __parseBody(await jsRequest(url, { ...options, headers: options.headers || {}, method: options.method || "GET" }));
};

const Miru = {
  pkg,
  name,
  website,
  request: (url, options) => __request(website, url, options),
  rawRequest: (url, options) => __rawRequest(url, options),
  // random real-browser identity (TLS fingerprint + matching User-Agent),
  // returns { status, headers, data, identity: { profile, userAgent } }
  openWebView: (url, options) => openWebView(url, options),
};
var latest = () => {
  throw new Error("not implement latest");
}
var search = () => {
  throw new Error("not implement search");
}
var createFilter = () => {
  throw new Error("not implement createFilter");
}
var detail = () => {
  throw new Error("not implement detail");
}
// V2 watch() MUST return a LIST OF MIRRORS, NOT the final link. The host maps
// the returned value into proto.ExtensionWatch and the frontend lets the user
// pick one mirror, then calls mirror(url) to resolve it.
//
// Accepted shapes (host accepts both):
//   - { groups: [{ title, mirrors: [{ name, url, headers }] }] }   (array form)
//   - { groups: { "Server 1": [{ name, url, headers }], ... } }    (object form,
//     keyed by group title -- recommended, see example below)
//
// Example:
//   var watch = (url) => {
//     const groups = {
//       "Server 1": [{ name: "Mirror 1", url: "https://.../1", headers: {} }],
//       "Server 2": [{ name: "Mirror 2", url: "https://.../2", headers: {} }],
//     };
//     return {
//       groups: Object.keys(groups).map((title) => ({
//         title: title,
//         mirrors: groups[title],
//       })),
//     };
//   };
var watch = () => {
  throw new Error("not implement watch");
}

// V2 mirror(url) receives the mirror URL the user picked from watch() and MUST
// return the FINAL per-type watch object for that mirror (one of the proto
// watch shapes dictated by the extension's @type). This is exactly the shape
// that V1 watch() returned -- "V2 mirror is like V1 watch on all resources".
// For bangumi that is:
//   { type: "hls" | "mp4" | "torrent" | "magnet", url, headers: { ... } }
// NOTE the `type` field is the CONTENT type (hls/mp4/torrent/magnet), NEVER
// the extension type ("bangumi"). The host routes the result into the matching
// MirrorResponse variant.
//
// Example:
//   var mirror = (url) => {
//     const decoded = decode_url(url);
//     return {
//       type: "hls",
//       url: decoded,
//       headers: {
//         "User-Agent": "Mozilla/5.0 ...",
//         "Referer": "https://example.com/",
//       },
//     };
//   };
var mirror = (url) => {
  throw new Error("not implement mirror");
}
var checkUpdate = () => {
  throw new Error("not implement checkUpdate");
}
async function load() { }

var throwError = (message) => {
  throw new Error(message);
}

// Cross-call state for V2 is captured and rebuilt by the HOST (see
// pkg/extension/js/instance_state.go): the goja VM is disposed after every
// call, and the host keeps a structural copy of the extension's own globals
// (`var` / implicit globals on globalThis; the host's own keys and the
// entry-points above are excluded) which it re-instantiates on the fresh VM at
// the start of the next call. Functions, objects, Date/RegExp/Map/Set/
// TypedArray/BigInt all keep their original structure. No JS helper is
// involved. Top-level `let`/`const` bindings are NOT on globalThis, so they
// reset per call by design; state that must survive belongs on
// `globalThis.x = ...`, which the snapshot carries.