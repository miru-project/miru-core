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

class V1Element {
  constructor(document) {
    this.document = document;
    this.content = document.outerHTML;
  }


  querySelector(selector) {
    this.document= this.document.querySelector(selector);
    this.content = this.document.outerHTML;
    return this;
  }

  removeSelector(selector) {
    const removeNode = this.document.querySelector(selector);
    if (removeNode && removeNode.parentNode) {
      removeNode.parentNode.removeChild(removeNode);
    }
    this.content = this.document.documentElement.outerHTML;
    return this;
  }

  getAttributeText(attr) {
    return this.document.getAttribute(attr);
  }

  querySelectorAll(selector) {
    const nodes = this.document.querySelectorAll(selector);
    return nodes.map(function (e) {
      const c = e
      c.content = e.outerHTML;
      return c;
    });
  }


  get text() {
    return this.document.textContent;
  }

  get outerHTML() {
    return this.document.outerHTML;
  }

  get innerHTML() {
    return this.document.innerHTML;
  }
}




class Extension {
  constructor(webSite) {
    this.webSite = webSite;
  }

  async request(url, options) {
    return __request(this.webSite, url, options);
  }

  async rawRequest(url, options) {
    return __rawRequest(url, options);
  }

  // openWebView: request through a random real-browser identity
  // (TLS fingerprint / JA3-JA4 + matching User-Agent), returns
  // { status, headers, data, identity: { profile, userAgent } }
  async openWebView(url, options) {
    return await openWebView(url, options);
  }

  querySelector(content, selector) {
    const {parseHTML} = require("linkedom")
    const { document } = parseHTML(content);
    const e = new V1Element(document).querySelector(selector)
    return e;
  }

  queryXPath(content, selector) {
    throw new Error("queryXPath is not supported, use querySelector");
  }
  querySelectorAll(content, selector) {
    const {parseHTML} = require("linkedom")
    const { document } = parseHTML(content);
    const e = document.querySelectorAll(selector).map(function (e) {
      const c = new V1Element(e)
      return c;
    })
    return e;
  }

  async getAttributeText(content, selector, attr) {
    const {parseHTML} = require("linkedom")
    const { document } = parseHTML(content);
    const node = document.querySelector(selector);
    return node ? node.getAttribute(attr) : null;
  }

  popular(page) {
    throw new Error("not implement popular");
  }

  latest(page) {
    throw new Error("not implement latest");
  }

  search(kw, page, filter) {
    throw new Error("not implement search");
  }

  createFilter(filter) {
    throw new Error("not implement createFilter");
  }

  detail(url) {
    throw new Error("not implement detail");
  }

  // V1 watch(url) returns the FINAL watchable resource DIRECTLY (no mirror
  // step). The returned shape follows the extension's @type: for bangumi a
  // per-type object { type: "hls"|"mp4"|"torrent"|"magnet", url, headers },
  // for manga a list of page URLs, for fikushon a list of text content, for
  // all a combined object. NOTE the bangumi `type` is the CONTENT type
  // (hls/mp4/torrent/magnet), never the extension type ("bangumi"). This is
  // exactly the shape V2 mirror() produces -- V1 watch() and V2 mirror() are
  // the same final-link step, just reached differently. The host resolves any
  // magnet:/torrent link into a downloadable handle. V1 has no mirror()
  // function.
  watch(url) {
    throw new Error("not implement watch");
  }

  tags(url) {
    throw new Error("not implement watch");
  }

  checkUpdate(url) {
    throw new Error("not implement checkUpdate");
  }

  async getSetting(key) {
    return getSetting(key);
  }

  async registerSetting(settings) {
    return await registerSetting(settings);
  }

  async setSetting(key, value) {
    return setSetting(key, value);
  }

  async listCookies(url) {
    return await getCookies(url);
  }

  async setCookies(url, cookies) {
    return await setCookies(url, cookies);
  }

  async load() { }
}
// Cross-call state for V1 is captured and rebuilt by the HOST (see
// pkg/extension/js/instance_state.go): the goja VM is disposed after every
// call, and the host keeps a structural copy of the `ext` instance's own
// properties (functions, objects, Date/RegExp/Map/Set/TypedArray/BigInt all
// preserved) which it re-instantiates on the fresh VM at the start of the next
// call. No JS helper is involved.
// Miru object exposed to V1 extensions. It is the SAME surface as the V2
// runtime's Miru object, so an extension can use Miru.request/rawRequest
// identically on both API versions. Cross-call state needs no helper: the host
// snapshots the `ext` instance's own properties after every call and restores
// them at the start of the next one (see the comment above). pkg/name/website
// are injected by the host (the sprintf placeholders at the top of this file).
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
