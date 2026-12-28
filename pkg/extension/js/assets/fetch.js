// Web fetch API on top of the host's __fetch. Differences from browsers: no
// streams (Response.body), no CORS, a string body gets no default Content-Type,
// redirect: "manual" returns the real 3xx response.
// Host-only fetch options: timeout, tls_config, data, request_body.
(function (hostFetch, utf8Encode, utf8Decode) {
  "use strict";

  class DOMException extends Error {
    constructor(message = "", name = "Error") {
      super(message);
      this.name = name;
    }
  }

  // ---- Headers

  const headerName = (name) => {
    name = String(name).toLowerCase();
    if (!/^[!#$%&'*+\-.^_`|~0-9a-z]+$/.test(name)) {
      throw new TypeError(`Invalid header name: "${name}"`);
    }
    return name;
  };

  class Headers {
    #map = new Map();

    constructor(init) {
      if (init === undefined || init === null) return;
      if (typeof init !== "object") throw new TypeError("Headers: init must be an object");
      const pairs = typeof init[Symbol.iterator] === "function"
        ? init
        : Object.keys(init).map((name) => [name, init[name]]);
      for (const [name, value] of pairs) this.append(name, value);
    }
    append(name, value) {
      name = headerName(name);
      value = String(value).trim();
      this.#map.set(name, this.#map.has(name) ? `${this.#map.get(name)}, ${value}` : value);
    }
    set(name, value) {
      this.#map.set(headerName(name), String(value).trim());
    }
    get(name) {
      name = headerName(name);
      return this.#map.has(name) ? this.#map.get(name) : null;
    }
    has(name) {
      return this.#map.has(headerName(name));
    }
    delete(name) {
      this.#map.delete(headerName(name));
    }
    forEach(callback, thisArg) {
      for (const [name, value] of this) callback.call(thisArg, value, name, this);
    }
    *entries() {
      for (const name of [...this.#map.keys()].sort()) yield [name, this.#map.get(name)];
    }
    *keys() {
      for (const [name] of this) yield name;
    }
    *values() {
      for (const [, value] of this) yield value;
    }
    [Symbol.iterator]() {
      return this.entries();
    }
  }

  // ---- bodies: null, a string, or an ArrayBuffer

  const isParams = (v) => typeof URLSearchParams === "function" && v instanceof URLSearchParams;
  const toBody = (v) => {
    if (v === undefined || v === null) return null;
    if (v instanceof ArrayBuffer) return v.slice(0);
    if (ArrayBuffer.isView(v)) return v.buffer.slice(v.byteOffset, v.byteOffset + v.byteLength);
    return String(v);
  };

  class Body {
    #text;
    #buffer;
    #used = false;

    constructor(text, buffer) {
      this.#text = text;
      this.#buffer = buffer;
    }
    get bodyUsed() {
      return this.#used;
    }
    #consume() {
      if (this.#used) throw new TypeError("Body has already been read");
      this.#used = this.#text !== undefined;
    }
    async text() {
      this.#consume();
      return this.#text === undefined ? "" : this.#text();
    }
    async json() {
      return JSON.parse(await this.text());
    }
    async arrayBuffer() {
      this.#consume();
      return this.#buffer === undefined ? new ArrayBuffer(0) : this.#buffer();
    }
    async bytes() {
      return new Uint8Array(await this.arrayBuffer());
    }
    _source() {
      if (this.#used) throw new TypeError("Body has already been read");
      return [this.#text, this.#buffer];
    }
  }

  const sourceOf = (body) => {
    if (body === null) return [];
    if (typeof body === "string") return [() => body, () => utf8Encode(body)];
    return [() => utf8Decode(body), () => body.slice(0)];
  };

  // ---- AbortController

  const abort = Symbol("abort");

  class AbortSignal {
    #listeners = [];
    aborted = false;
    reason = undefined;
    onabort = null;

    static abort(reason) {
      const signal = new AbortSignal();
      signal[abort](reason);
      return signal;
    }
    static timeout(ms) {
      const signal = new AbortSignal();
      setTimeout(() => signal[abort](new DOMException("The operation timed out.", "TimeoutError")), ms);
      return signal;
    }
    throwIfAborted() {
      if (this.aborted) throw this.reason;
    }
    addEventListener(type, listener, options) {
      if (type !== "abort" || !listener || this.#listeners.some((l) => l.listener === listener)) return;
      this.#listeners.push({ listener, once: !!(options && options.once) });
    }
    removeEventListener(type, listener) {
      if (type === "abort") this.#listeners = this.#listeners.filter((l) => l.listener !== listener);
    }
    [abort](reason) {
      if (this.aborted) return;
      this.aborted = true;
      this.reason = reason === undefined ? new DOMException("The operation was aborted.", "AbortError") : reason;
      const event = { type: "abort", target: this };
      const listeners = this.#listeners.map((l) => l.listener);
      this.#listeners = this.#listeners.filter((l) => !l.once);
      if (this.onabort) listeners.unshift(this.onabort);
      for (const listener of listeners) {
        try {
          typeof listener === "function" ? listener.call(this, event) : listener.handleEvent(event);
        } catch (e) {
          console.error(String(e));
        }
      }
    }
  }

  class AbortController {
    signal = new AbortSignal();
    abort(reason) {
      this.signal[abort](reason);
    }
  }

  // ---- Request / Response

  const hostOptions = ["timeout", "tls_config", "data", "request_body"];
  const methods = ["DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT"];

  class Request extends Body {
    #body;
    #host = {};

    constructor(input, init) {
      init = init || {};
      const from = input instanceof Request ? input : null;
      let url = from ? from.url : input;
      // older extensions: fetch({ url, method, headers, ... })
      if (!from && input && typeof input === "object" && input.href === undefined && typeof input.url === "string") {
        url = input.url;
        init = { ...input, ...init };
      }
      const body = init.body !== undefined ? toBody(init.body) : from ? from.#body : null;
      super(...(from && init.body === undefined ? from._source() : sourceOf(body)));

      const method = String(init.method || (from ? from.method : "GET"));
      this.url = String(url);
      this.method = methods.includes(method.toUpperCase()) ? method.toUpperCase() : method;
      if (!methods.includes(this.method)) throw new TypeError(`Unsupported request method: ${method}`);
      if (body !== null && (this.method === "GET" || this.method === "HEAD")) {
        throw new TypeError("Request with GET/HEAD method cannot have body");
      }
      this.headers = new Headers(init.headers || (from ? from.headers : undefined));
      if (isParams(init.body) && !this.headers.has("content-type")) {
        this.headers.set("content-type", "application/x-www-form-urlencoded;charset=UTF-8");
      }
      this.redirect = init.redirect || (from ? from.redirect : "follow");
      if (!["follow", "error", "manual"].includes(this.redirect)) {
        throw new TypeError(`Invalid redirect mode: ${this.redirect}`);
      }
      this.signal = init.signal || (from ? from.signal : new AbortSignal());
      this.#body = body;
      if (from) Object.assign(this.#host, from.#host);
      for (const key of hostOptions) {
        if (init[key] !== undefined) this.#host[key] = init[key];
      }
    }
    clone() {
      return new Request(this);
    }
    _hostOptions() {
      const options = {
        ...this.#host,
        method: this.method,
        redirect: this.redirect,
        headers: Object.fromEntries(this.headers),
      };
      if (this.#body !== null) options.body = this.#body;
      return options;
    }
  }

  class Response extends Body {
    constructor(body, init) {
      init = init || {};
      super(...(init._source || sourceOf(toBody(body))));
      const status = init.status === undefined ? 200 : Number(init.status);
      if (!(status >= 200 && status <= 599)) throw new RangeError(`Invalid response status: ${init.status}`);
      this.status = status;
      this.ok = status < 300;
      this.statusText = init.statusText === undefined ? "" : String(init.statusText);
      this.headers = new Headers(init.headers);
      if (isParams(body) && !this.headers.has("content-type")) {
        this.headers.set("content-type", "application/x-www-form-urlencoded;charset=UTF-8");
      }
      this.url = init._url || "";
      this.redirected = !!init._redirected;
      this.type = init._url ? "basic" : "default";
    }
    static json(data, init) {
      const headers = new Headers(init && init.headers);
      if (!headers.has("content-type")) headers.set("content-type", "application/json");
      return new Response(JSON.stringify(data), { ...init, headers });
    }
    clone() {
      return new Response(null, {
        status: this.status,
        statusText: this.statusText,
        headers: this.headers,
        _source: this._source(),
        _url: this.url,
        _redirected: this.redirected,
      });
    }
  }

  // ---- fetch

  const fetch = async (input, init) => {
    const request = new Request(input, init);
    const { signal } = request;
    signal.throwIfAborted();

    let onAbort;
    const aborted = new Promise((_, reject) => {
      onAbort = () => reject(signal.reason);
      signal.addEventListener("abort", onAbort);
    });
    try {
      const res = await Promise.race([hostFetch(request.url, request._hostOptions()), aborted]);
      return new Response(null, {
        status: res.status,
        statusText: res.statusText,
        headers: res.headers,
        _source: [() => res.data, () => res.bytes()],
        _url: res.url,
        _redirected: res.redirected,
      });
    } catch (cause) {
      if (signal.aborted) throw signal.reason;
      const error = new TypeError(`fetch failed: ${cause.message}`);
      error.cause = cause;
      throw error;
    } finally {
      signal.removeEventListener("abort", onAbort);
    }
  };

  Object.assign(globalThis, { DOMException, Headers, AbortSignal, AbortController, Request, Response, fetch });
});
