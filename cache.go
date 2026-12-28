/*
MIT License

Copyright (c) 2018 Victor Springer

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const cacheStatusCodeHeader = "Http-Cache-Status-Code"

const methodPurge = "PURGE"

// CacheEventType identifies an observed cache middleware event.
type CacheEventType string

const (
	// CacheEventHit means a valid cached response was served.
	CacheEventHit CacheEventType = "hit"

	// CacheEventMiss means no cached response was found.
	CacheEventMiss CacheEventType = "miss"

	// CacheEventStale means an expired cached response was found and released.
	CacheEventStale CacheEventType = "stale"

	// CacheEventRefresh means a cached response was explicitly released.
	CacheEventRefresh CacheEventType = "refresh"

	// CacheEventStore means a response was stored in cache.
	CacheEventStore CacheEventType = "store"

	// CacheEventPurge means a cached response was explicitly purged.
	CacheEventPurge CacheEventType = "purge"
)

// CacheEvent is passed to an observer when cache middleware events happen.
type CacheEvent struct {
	Type       CacheEventType
	Request    *http.Request
	Key        uint64
	StatusCode int
}

// Observer receives cache middleware events.
type Observer func(CacheEvent)

// Response is the cached response data structure.
type Response struct {
	// Value is the cached response value.
	Value []byte

	// Header is the cached response header.
	Header http.Header

	// Expiration is the cached response expiration date.
	Expiration time.Time

	// LastAccess is the last date a cached response was accessed.
	// Used by LRU and MRU algorithms.
	LastAccess time.Time

	// Frequency is the count of times a cached response is accessed.
	// Used for LFU and MFU algorithms.
	Frequency int

	// CanonicalKey is a fingerprint of the request inputs (URL, vary
	// headers and body) that produced this entry. The middleware
	// compares it against the incoming request on every hit so an
	// FNV-64 collision (or a manually corrupted entry) cannot serve
	// one client's response to another. Entries written by older
	// versions of this package have an empty CanonicalKey and bypass
	// verification for backward compatibility.
	CanonicalKey []byte
}

// Client data structure for HTTP cache middleware.
type Client struct {
	adapter             Adapter
	adapterTouch        AdapterTouch
	ttl                 time.Duration
	ttlSet              bool
	refreshKey          string
	methods             []string
	skipCacheHeader     string
	skipCachePathRegex  *regexp.Regexp
	varyHeaders         []string
	statusCodeFilter    func(int) bool
	writeExpiresHeader  bool
	observer            Observer
	purgeEnabled        bool
	maxBodySize         int
	singleflightEnabled bool
	respectCacheControl bool
	staleWindow         time.Duration
	sf                  singleflightGroup
}

// ClientOption is used to set Client settings.
type ClientOption func(c *Client) error

// Adapter interface for HTTP cache middleware client.
type Adapter interface {
	// Get retrieves the cached response by a given key. It also
	// returns true or false, whether it exists or not.
	Get(key uint64) ([]byte, bool)

	// Set caches a response for a given key until an expiration date.
	Set(key uint64, response []byte, expiration time.Time)

	// Release frees cache for a given key.
	Release(key uint64)
}

// AdapterTouch is an optional Adapter extension. When an adapter
// implements it, the middleware records each cache hit via Touch
// instead of re-encoding the response and calling Set, eliminating the
// read-modify-write lost-update race and the per-hit gob round-trip.
// Adapters that do not implement Touch keep receiving the legacy Set
// call so existing custom adapters retain their behavior.
type AdapterTouch interface {
	Touch(key uint64)
}

// Middleware is the HTTP cache middleware handler.
func (c *Client) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.purgeEnabled && r.Method == methodPurge && c.cacheableURIPath(r.URL) {
			key, _, err := c.key(r)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}

			c.adapter.Release(key)
			c.observe(CacheEventPurge, r, key, http.StatusNoContent)
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if c.cacheableMethod(r.Method) && c.cacheableURIPath(r.URL) {
			// Honor request-side Cache-Control when opted in. no-store
			// short-circuits both the lookup and the store paths; no-cache
			// only skips the lookup so the handler runs against the
			// origin while the response can still be stored.
			var reqCC cacheControl
			if c.respectCacheControl {
				reqCC = parseCacheControl(r.Header.Get("Cache-Control"))
				if reqCC.noStore {
					next.ServeHTTP(w, r)
					return
				}
			}

			key, fingerprint, err := c.key(r)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}

			// Refresh detection is opt-in via ClientWithRefreshKey; an empty
			// refreshKey would otherwise match URLs containing a bare "?=x"
			// (empty query key, non-empty value) and let any caller wipe the
			// cache entry.
			refreshed := false
			if c.refreshKey != "" {
				params := r.URL.Query()
				if _, ok := params[c.refreshKey]; ok {
					delete(params, c.refreshKey)
					r.URL.RawQuery = params.Encode()
					key, fingerprint, err = c.key(r)
					if err != nil {
						next.ServeHTTP(w, r)
						return
					}

					c.adapter.Release(key)
					c.observe(CacheEventRefresh, r, key, 0)
					refreshed = true
				}
			}
			if !refreshed && !reqCC.noCache {
				b, ok := c.adapter.Get(key)
				switch {
				case !ok:
					c.observe(CacheEventMiss, r, key, 0)
				default:
					response, decodeErr := decodeResponse(b)
					switch {
					case decodeErr != nil:
						// Corrupted or version-skewed entry: drop it and
						// fall through to the origin as a miss.
						c.adapter.Release(key)
						c.observe(CacheEventMiss, r, key, 0)
					case !canonicalKeyMatches(response.CanonicalKey, fingerprint):
						// FNV-64 collision (or corrupted entry from a
						// different logical request): release the stored
						// blob and serve a fresh response.
						c.adapter.Release(key)
						c.observe(CacheEventMiss, r, key, 0)
					case response.Valid():
						if c.adapterTouch != nil {
							c.adapterTouch.Touch(key)
						} else {
							// Legacy in-blob bookkeeping for adapters that
							// don't implement AdapterTouch. Subject to the
							// lost-update race under concurrency, but
							// preserved for backward compatibility.
							response.LastAccess = time.Now()
							response.Frequency++
							c.adapter.Set(key, response.Bytes(), response.Expiration)
						}

						statusCode := cachedStatusCode(response.Header)
						c.observe(CacheEventHit, r, key, statusCode)
						// Skip the wire writes for clients that already
						// disconnected. cachedStatusCode never returns 0
						// (it normalizes to http.StatusOK), so an
						// unconditional WriteHeader is safe.
						if r.Context().Err() != nil {
							return
						}
						writeHeader(w.Header(), response.Header)
						if c.writeExpiresHeader && !response.Expiration.IsZero() {
							w.Header().Set("Expires", response.Expiration.UTC().Format(http.TimeFormat))
						}
						w.WriteHeader(statusCode)
						w.Write(response.Value)
						return
					default:
						if c.staleWindow > 0 && time.Since(response.Expiration) <= c.staleWindow {
							// Within RFC 5861 stale-while-revalidate
							// window: serve stale immediately and
							// refresh the entry in the background.
							statusCode := cachedStatusCode(response.Header)
							c.observe(CacheEventHit, r, key, statusCode)
							c.scheduleRefresh(r, next, key, fingerprint)
							if r.Context().Err() != nil {
								return
							}
							writeHeader(w.Header(), response.Header)
							if c.writeExpiresHeader && !response.Expiration.IsZero() {
								w.Header().Set("Expires", response.Expiration.UTC().Format(http.TimeFormat))
							}
							w.WriteHeader(statusCode)
							w.Write(response.Value)
							return
						}
						c.adapter.Release(key)
						c.observe(CacheEventStale, r, key, 0)
					}
				}
			}

			// Requests that skipped the lookup must not join an in-flight
			// call: a background refresh can answer from the cache they
			// asked to bypass.
			if c.singleflightEnabled && !refreshed && !reqCC.noCache {
				payload, shared := c.sf.Do(strconv.FormatUint(key, 36), func() interface{} {
					cw := newCaptureWriter(c.maxBodySize)
					cw.spill = w
					next.ServeHTTP(cw, r)
					statusCode := cw.statusCodeValue()
					cw.shareable = c.shareableSnapshot(cw.header, cw.exceeded)
					if c.cacheableSnapshot(cw.header, cw.wrote, cw.exceeded, statusCode) {
						now := time.Now()
						ttl := c.responseTTL(cw.header)
						expires := time.Time{}
						if ttl > 0 {
							expires = now.Add(ttl)
						}
						response := Response{
							Value:        cw.body.Bytes(),
							Header:       cacheHeader(cw.header, statusCode),
							Expiration:   expires,
							LastAccess:   now,
							Frequency:    1,
							CanonicalKey: fingerprint,
						}
						c.adapter.Set(key, response.Bytes(), response.Expiration)
						c.observe(CacheEventStore, r, key, statusCode)
					}
					return cw
				})
				if cw, ok := payload.(*captureWriter); ok && cw != nil && (!shared || cw.shareable) {
					// A leader whose response outgrew the buffer already
					// streamed it to w through spill.
					if !cw.exceeded || cw.spill == nil {
						writeCapturedResponse(w, cw)
					}
				} else {
					c.serveAndStore(w, r, next, key, fingerprint)
				}
				return
			}

			c.serveAndStore(w, r, next, key, fingerprint)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// serveAndStore runs next against w directly, streaming the response to
// the client while buffering a copy, and stores that copy when it is
// cacheable. It is the path for requests that are not coalesced.
func (c *Client) serveAndStore(w http.ResponseWriter, r *http.Request, next http.Handler, key uint64, fingerprint []byte) {
	rw := newResponseWriter(w, c.maxBodySize)
	next.ServeHTTP(rw, r)

	statusCode := rw.statusCodeValue()
	value := rw.body.Bytes()
	now := time.Now()
	ttl := c.responseTTL(rw.Header())
	expires := time.Time{}
	if ttl > 0 {
		expires = now.Add(ttl)
	}
	if c.cacheableResponse(rw, statusCode) {
		response := Response{
			Value:        value,
			Header:       cacheHeader(rw.Header(), statusCode),
			Expiration:   expires,
			LastAccess:   now,
			Frequency:    1,
			CanonicalKey: fingerprint,
		}
		c.adapter.Set(key, response.Bytes(), response.Expiration)
		c.observe(CacheEventStore, r, key, statusCode)
	}
}

// scheduleRefresh kicks off a background revalidation of a stale entry.
// The work is coalesced through the same singleflight group used by
// ClientWithSingleflight, so a stampede of concurrent stale hits runs
// exactly one origin request. The refresh outlives the caller's
// context: it is given context.Background() so a disconnect on the
// triggering request does not abort the refill.
func (c *Client) scheduleRefresh(r *http.Request, next http.Handler, key uint64, fingerprint []byte) {
	cloned := r.Clone(context.Background())
	go c.refresh(cloned, next, key, fingerprint)
}

// refresh runs one background revalidation. Its singleflight closure must
// return a *captureWriter on every path because foreground misses with
// ClientWithSingleflight can join the same call; a nil result (the
// handler panicked) makes each follower serve its own request. Handler
// panics are recovered here, since nothing above this goroutine would,
// and logged with a stack trace except for http.ErrAbortHandler.
func (c *Client) refresh(r *http.Request, next http.Handler, key uint64, fingerprint []byte) {
	defer func() {
		if v := recover(); v != nil && v != http.ErrAbortHandler {
			log.Printf("http-cache: panic in background refresh: %v\n%s", v, debug.Stack())
		}
	}()
	c.sf.Do(strconv.FormatUint(key, 36), func() interface{} {
		if b, ok := c.adapter.Get(key); ok {
			if resp, err := decodeResponse(b); err == nil && resp.Valid() && canonicalKeyMatches(resp.CanonicalKey, fingerprint) {
				cw := newCaptureWriter(0)
				cw.shareable = true
				cw.header = cloneHeader(resp.Header)
				if c.writeExpiresHeader && !resp.Expiration.IsZero() {
					cw.header.Set("Expires", resp.Expiration.UTC().Format(http.TimeFormat))
				}
				cw.WriteHeader(cachedStatusCode(resp.Header))
				cw.Write(resp.Value)
				return cw
			}
		}
		cw := newCaptureWriter(c.maxBodySize)
		next.ServeHTTP(cw, r)
		statusCode := cw.statusCodeValue()
		cw.shareable = c.shareableSnapshot(cw.header, cw.exceeded)
		if !c.cacheableSnapshot(cw.header, cw.wrote, cw.exceeded, statusCode) {
			return cw
		}
		now := time.Now()
		ttl := c.responseTTL(cw.header)
		expires := time.Time{}
		if ttl > 0 {
			expires = now.Add(ttl)
		}
		response := Response{
			Value:        cw.body.Bytes(),
			Header:       cacheHeader(cw.header, statusCode),
			Expiration:   expires,
			LastAccess:   now,
			Frequency:    1,
			CanonicalKey: fingerprint,
		}
		c.adapter.Set(key, response.Bytes(), response.Expiration)
		c.observe(CacheEventStore, r, key, statusCode)
		return cw
	})
}

// Drop releases the cache entry matching the given request. The caller's
// *http.Request is left unmodified: its URL.RawQuery is not reordered
// and its Body remains readable after the call returns.
func (c *Client) Drop(r *http.Request) error {
	// Read the body up front so the caller gets a fresh reader and we
	// can hand a separate, equivalent copy to c.key.
	var bodyBytes []byte
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return err
		}
		bodyBytes = b
		r.Body = io.NopCloser(bytes.NewBuffer(b))
	}

	cloned := *r
	if r.URL != nil {
		u := *r.URL
		cloned.URL = &u
	}
	if bodyBytes != nil {
		cloned.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
	}

	key, _, err := c.key(&cloned)
	if err != nil {
		return err
	}
	c.adapter.Release(key)
	return nil
}

func (c *Client) cacheableResponse(rw *responseWriter, statusCode int) bool {
	return c.cacheableSnapshot(rw.Header(), rw.wrote, rw.exceeded, statusCode)
}

func (c *Client) cacheableSnapshot(header http.Header, wrote, exceeded bool, statusCode int) bool {
	if !wrote {
		// Handlers that return without calling Write or WriteHeader
		// (early error returns, hijacked connections, abandoned RPCs)
		// would otherwise be cached as an empty 200 OK response and
		// served back to every subsequent request.
		return false
	}
	if !c.statusCodeFilter(statusCode) {
		return false
	}
	return c.shareableSnapshot(header, exceeded)
}

// shareableSnapshot reports whether a singleflight leader's response may
// be handed to the followers coalesced on the same key. Unlike
// cacheableSnapshot it ignores the status filter and empty responses, so
// a stampede against a failing origin still collapses into one call. It
// refuses responses the application marked as uncacheable, which may be
// specific to the leader's client, and responses too large to buffer.
func (c *Client) shareableSnapshot(header http.Header, exceeded bool) bool {
	if exceeded {
		return false
	}
	// A cookie is meant for one client, so a response that sets one must
	// not reach another, from the cache or through singleflight.
	if setsCookie(header) {
		return false
	}
	if c.respectCacheControl {
		cc := parseCacheControl(header.Get("Cache-Control"))
		if cc.noStore || cc.noCache || cc.private {
			return false
		}
	}
	if c.skipCacheHeader == "" {
		return true
	}
	return header.Get(c.skipCacheHeader) == ""
}

// setsCookie matches the name in any case: a handler can write to the
// header map without canonicalizing it, and clients still accept the cookie.
func setsCookie(header http.Header) bool {
	for name, values := range header {
		if len(values) > 0 && strings.EqualFold(name, "Set-Cookie") {
			return true
		}
	}
	return false
}

// responseTTL returns the duration the middleware should keep this
// response cached. When ClientWithRespectCacheControl is enabled the
// response's s-maxage / max-age override the client default.
func (c *Client) responseTTL(header http.Header) time.Duration {
	if c.respectCacheControl {
		cc := parseCacheControl(header.Get("Cache-Control"))
		if cc.hasSMaxAge {
			return cc.sMaxAge
		}
		if cc.hasMaxAge {
			return cc.maxAge
		}
	}
	return c.ttl
}

// cacheControl is a tiny subset of RFC 7234 directives recognized by
// ClientWithRespectCacheControl. Unknown directives are intentionally
// ignored so this stays a behavior-preserving opt-in.
type cacheControl struct {
	noStore    bool
	noCache    bool
	private    bool
	maxAge     time.Duration
	hasMaxAge  bool
	sMaxAge    time.Duration
	hasSMaxAge bool
}

func parseCacheControl(h string) cacheControl {
	var cc cacheControl
	if h == "" {
		return cc
	}
	for _, raw := range strings.Split(h, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		name, value, _ := strings.Cut(raw, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		value = strings.TrimSpace(value)
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			value = value[1 : len(value)-1]
		}
		switch name {
		case "no-store":
			cc.noStore = true
		case "no-cache":
			cc.noCache = true
		case "private":
			cc.private = true
		case "max-age":
			if n, err := strconv.Atoi(value); err == nil && n >= 0 {
				cc.maxAge = time.Duration(n) * time.Second
				cc.hasMaxAge = true
			}
		case "s-maxage":
			if n, err := strconv.Atoi(value); err == nil && n >= 0 {
				cc.sMaxAge = time.Duration(n) * time.Second
				cc.hasSMaxAge = true
			}
		}
	}
	return cc
}

func (c *Client) cacheableMethod(method string) bool {
	for _, m := range c.methods {
		if method == m {
			return true
		}
	}
	return false
}

func (c *Client) cacheableURIPath(URL *url.URL) bool {
	if c.skipCachePathRegex == nil {
		return true
	}
	return !c.skipCachePathRegex.MatchString(URL.Path)
}

func (c *Client) key(r *http.Request) (uint64, []byte, error) {
	sortURLParams(r.URL)
	// POST keys include the body. PURGE has to mirror that so it can
	// invalidate a cached POST entry; without this, PURGE would always
	// compute the body-less key and silently fail to find anything
	// stored under URL+body.
	bodyKeyed := r.Body != nil &&
		(r.Method == http.MethodPost || r.Method == methodPurge)
	if !bodyKeyed {
		urlStr := r.URL.String()
		return generateKeyWithHeaders(urlStr, r.Header, c.varyHeaders),
			canonicalFingerprint(urlStr, nil, r.Header, c.varyHeaders),
			nil
	}

	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return 0, nil, err
	}

	r.Body = io.NopCloser(bytes.NewBuffer(body))
	urlStr := r.URL.String()
	return generateKeyWithBodyAndHeaders(urlStr, body, r.Header, c.varyHeaders),
		canonicalFingerprint(urlStr, body, r.Header, c.varyHeaders),
		nil
}

// canonicalKeyMatches returns true when the stored canonical key matches
// the incoming request's fingerprint. An empty stored key (entries
// written by older versions of this package) bypasses verification to
// preserve backward compatibility with persistent caches.
func canonicalKeyMatches(stored, fingerprint []byte) bool {
	if len(stored) == 0 {
		return true
	}
	return bytes.Equal(stored, fingerprint)
}

// sha256Pool reuses hash.Hash instances across canonicalFingerprint
// calls. The hasher's internal state is reset before use, so the only
// state carried across calls is the ~250 bytes of internal buffers that
// would otherwise be allocated per request.
var sha256Pool = sync.Pool{
	New: func() interface{} { return sha256.New() },
}

// canonicalFingerprint hashes the request inputs that go into the cache
// key with SHA-256. The middleware stores the fingerprint with each
// cached response and verifies it on every hit so an FNV-64 collision
// cannot serve one request's response to another.
func canonicalFingerprint(URL string, body []byte, headers http.Header, varyHeaders []string) []byte {
	h := sha256Pool.Get().(hash.Hash)
	h.Reset()
	defer sha256Pool.Put(h)

	h.Write([]byte(URL))
	for _, name := range varyHeaders {
		canonName := http.CanonicalHeaderKey(name)
		h.Write([]byte{0})
		h.Write([]byte(canonName))
		for _, v := range headers.Values(canonName) {
			h.Write([]byte{0})
			h.Write([]byte(v))
		}
	}
	if len(body) > 0 {
		h.Write([]byte{0})
		h.Write(body)
	}
	return h.Sum(nil)
}

func (c *Client) observe(eventType CacheEventType, r *http.Request, key uint64, statusCode int) {
	if c.observer == nil {
		return
	}

	c.observer(CacheEvent{
		Type:       eventType,
		Request:    r,
		Key:        key,
		StatusCode: statusCode,
	})
}

func cacheHeader(header http.Header, statusCode int) http.Header {
	cachedHeader := cloneHeader(header)
	cachedHeader.Del(cacheStatusCodeHeader)
	if statusCode != http.StatusOK {
		cachedHeader.Set(cacheStatusCodeHeader, strconv.Itoa(statusCode))
	}
	return cachedHeader
}

func cachedStatusCode(header http.Header) int {
	statusCode := header.Get(cacheStatusCodeHeader)
	if statusCode == "" {
		return http.StatusOK
	}
	code, err := strconv.Atoi(statusCode)
	if err != nil || code < 100 {
		return http.StatusOK
	}
	return code
}

func cloneHeader(header http.Header) http.Header {
	cloned := make(http.Header, len(header))
	for k, values := range header {
		cloned[k] = append([]string(nil), values...)
	}
	return cloned
}

func writeHeader(dst http.Header, src http.Header) {
	for k, values := range src {
		if k == cacheStatusCodeHeader {
			continue
		}
		// Use a fresh slice per key. Set-Cookie and other multi-valued
		// headers MUST be emitted as separate values; joining them with a
		// comma corrupts cookies whose Expires attribute contains a comma.
		dst[k] = append([]string(nil), values...)
	}
}

// BytesToResponse converts bytes array into Response data structure.
// Decoding errors are silently swallowed for backward compatibility;
// the middleware uses decodeResponse internally so it can detect
// corruption and treat the entry as a cache miss.
func BytesToResponse(b []byte) Response {
	r, _ := decodeResponse(b)
	return r
}

// decodeResponse returns a Response and any error from the gob decoder
// so callers can distinguish empty/corrupt entries from zero-valued ones.
// It also returns an error for entries that set a cookie: versions that
// stored them may have left some in a persistent adapter.
func decodeResponse(b []byte) (Response, error) {
	var r Response
	if len(b) == 0 {
		return r, errors.New("cache: empty response payload")
	}
	dec := gob.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&r); err != nil {
		return Response{}, err
	}
	if setsCookie(r.Header) {
		return r, errors.New("cache: stored response sets a cookie")
	}
	return r, nil
}

// Valid returns whether the response can still be served from cache.
func (r Response) Valid() bool {
	return r.Expiration.IsZero() || r.Expiration.After(time.Now())
}

// Bytes converts Response data structure into bytes array.
func (r Response) Bytes() []byte {
	var b bytes.Buffer
	enc := gob.NewEncoder(&b)
	enc.Encode(&r)

	return b.Bytes()
}

func sortURLParams(URL *url.URL) {
	params := URL.Query()
	for _, param := range params {
		sort.Slice(param, func(i, j int) bool {
			return param[i] < param[j]
		})
	}
	URL.RawQuery = params.Encode()
}

// KeyAsString can be used by adapters to convert the cache key from uint64 to string.
func KeyAsString(key uint64) string {
	return strconv.FormatUint(key, 36)
}

func generateKey(URL string) uint64 {
	hash := fnv.New64a()
	hash.Write([]byte(URL))

	return hash.Sum64()
}

func generateKeyWithBody(URL string, body []byte) uint64 {
	hash := fnv.New64a()
	hash.Write([]byte(URL))
	hash.Write(body)

	return hash.Sum64()
}

func generateKeyWithHeaders(URL string, headers http.Header, varyHeaders []string) uint64 {
	if len(varyHeaders) == 0 {
		return generateKey(URL)
	}

	hash := fnv.New64a()
	writeKeyPart(hash, URL)
	writeHeaders(hash, headers, varyHeaders)

	return hash.Sum64()
}

func generateKeyWithBodyAndHeaders(URL string, body []byte, headers http.Header, varyHeaders []string) uint64 {
	if len(varyHeaders) == 0 {
		return generateKeyWithBody(URL, body)
	}

	hash := fnv.New64a()
	writeKeyPart(hash, URL)
	writeHeaders(hash, headers, varyHeaders)
	hash.Write(body)

	return hash.Sum64()
}

func writeHeaders(hash hash.Hash64, headers http.Header, varyHeaders []string) {
	for _, header := range varyHeaders {
		name := http.CanonicalHeaderKey(header)
		writeKeyPart(hash, name)
		for _, value := range headers.Values(name) {
			writeKeyPart(hash, value)
		}
	}
}

func writeKeyPart(hash hash.Hash64, value string) {
	hash.Write([]byte{0})
	hash.Write([]byte(value))
}

// NewClient initializes the cache HTTP middleware client with the given
// options.
func NewClient(opts ...ClientOption) (*Client, error) {
	c := &Client{}

	for _, opt := range opts {
		if err := opt(c); err != nil {
			return nil, err
		}
	}

	if c.adapter == nil {
		return nil, errors.New("cache client adapter is not set")
	}
	if !c.ttlSet {
		return nil, errors.New("cache client ttl is not set")
	}
	if c.methods == nil {
		c.methods = []string{http.MethodGet}
	}
	if c.statusCodeFilter == nil {
		c.statusCodeFilter = func(statusCode int) bool {
			return statusCode < 400
		}
	}

	return c, nil
}

// ClientWithAdapter sets the adapter type for the HTTP cache
// middleware client.
func ClientWithAdapter(a Adapter) ClientOption {
	return func(c *Client) error {
		c.adapter = a
		if t, ok := a.(AdapterTouch); ok {
			c.adapterTouch = t
		} else {
			c.adapterTouch = nil
		}
		return nil
	}
}

// ClientWithTTL sets how long each response is going to be cached.
func ClientWithTTL(ttl time.Duration) ClientOption {
	return func(c *Client) error {
		if int64(ttl) < 0 {
			return fmt.Errorf("cache client ttl %v is invalid", ttl)
		}

		c.ttl = ttl
		c.ttlSet = true

		return nil
	}
}

// ClientWithRefreshKey sets the parameter key used to free a request
// cached response. Optional setting.
func ClientWithRefreshKey(refreshKey string) ClientOption {
	return func(c *Client) error {
		c.refreshKey = refreshKey
		return nil
	}
}

// ClientWithMethods sets the acceptable HTTP methods to be cached.
// Optional setting. If not set, default is "GET".
func ClientWithMethods(methods []string) ClientOption {
	return func(c *Client) error {
		for _, method := range methods {
			if method != http.MethodGet && method != http.MethodPost {
				return fmt.Errorf("invalid method %s", method)
			}
		}
		c.methods = methods
		return nil
	}
}

// ClientWithStatusCodeFilter sets the response status codes that can be cached.
// Optional setting. If not set, responses below 400 are cached.
func ClientWithStatusCodeFilter(filter func(int) bool) ClientOption {
	return func(c *Client) error {
		if filter == nil {
			return errors.New("cache client status code filter is not set")
		}
		c.statusCodeFilter = filter
		return nil
	}
}

// ClientWithSkipCacheResponseHeader sets a response header that prevents
// successful responses from being stored. Responses with a Set-Cookie
// header are never stored, with or without this option.
func ClientWithSkipCacheResponseHeader(header string) ClientOption {
	return func(c *Client) error {
		c.skipCacheHeader = header
		return nil
	}
}

// ClientWithSkipCacheURIPathRegex skips cache lookup and storage for matching
// request URL paths.
func ClientWithSkipCacheURIPathRegex(pathRegex *regexp.Regexp) ClientOption {
	return func(c *Client) error {
		c.skipCachePathRegex = pathRegex
		return nil
	}
}

// ClientWithVaryHeaders includes selected request headers in cache keys.
func ClientWithVaryHeaders(headers []string) ClientOption {
	return func(c *Client) error {
		c.varyHeaders = headers
		return nil
	}
}

// ClientWithExpiresHeader enables middleware to add an Expires header to responses.
// Optional setting. If not set, default is false.
func ClientWithExpiresHeader() ClientOption {
	return func(c *Client) error {
		c.writeExpiresHeader = true
		return nil
	}
}

// ClientWithObserver sets a function that receives cache middleware events.
// Optional setting.
func ClientWithObserver(observer Observer) ClientOption {
	return func(c *Client) error {
		if observer == nil {
			return errors.New("cache client observer is not set")
		}
		c.observer = observer
		return nil
	}
}

// ClientWithPurge enables handling PURGE requests by releasing matching cache entries.
// Optional setting.
func ClientWithPurge() ClientOption {
	return func(c *Client) error {
		c.purgeEnabled = true
		return nil
	}
}

// ClientWithSingleflight coalesces concurrent cache misses for the same
// key so the origin handler runs only once per cache-miss batch, also when
// it fails. Waiting callers receive the leader's response unless it must
// not reach another client: responses marked private, no-store or no-cache
// (with ClientWithRespectCacheControl), responses carrying a Set-Cookie
// header or the ClientWithSkipCacheResponseHeader header, and responses
// larger than ClientWithMaxBodySize. In those cases each waiting caller
// runs its own request. Defaults off so callers who depend on per-request
// handler invocations are not surprised.
//
// Requests containing the configured refresh query parameter bypass
// singleflight. Requests with Cache-Control: no-cache also bypass it when
// ClientWithRespectCacheControl is enabled. These requests run the origin
// handler independently and can still store cacheable responses.
func ClientWithSingleflight() ClientOption {
	return func(c *Client) error {
		c.singleflightEnabled = true
		return nil
	}
}

// ClientWithStaleWhileRevalidate enables RFC 5861 stale-while-revalidate
// semantics: an expired entry whose Expiration is no older than window
// is served from cache immediately while a single background goroutine
// refreshes it from the origin. Concurrent stale hits coalesce so only
// one refresh runs per key at a time. Defaults to 0 (off), in which
// case expired entries continue to fall through to the existing
// release-and-miss path.
//
// Panics in the background handler are recovered and logged with a stack
// trace; http.ErrAbortHandler is recovered without logging.
func ClientWithStaleWhileRevalidate(window time.Duration) ClientOption {
	return func(c *Client) error {
		if window < 0 {
			return fmt.Errorf("cache client stale-while-revalidate window %v is invalid", window)
		}
		c.staleWindow = window
		return nil
	}
}

// ClientWithRespectCacheControl makes the middleware honor a small but
// useful subset of RFC 7234 Cache-Control directives on both requests
// and responses:
//
//   - Request Cache-Control: no-store -> bypass the cache entirely
//     (no lookup, no store).
//   - Request Cache-Control: no-cache -> skip the cache lookup so the
//     handler always runs, but still store the response.
//   - Response Cache-Control: no-store, no-cache, or private -> do not
//     store the response.
//   - Response Cache-Control: s-maxage=N / max-age=N -> override the
//     client's default TTL for this response (s-maxage wins, matching
//     shared-cache semantics).
//
// Defaults off so existing applications that emit Cache-Control purely
// for downstream clients see no behavior change.
func ClientWithRespectCacheControl() ClientOption {
	return func(c *Client) error {
		c.respectCacheControl = true
		return nil
	}
}

// ClientWithMaxBodySize caps the response body bytes the middleware will
// buffer and cache. Responses that grow past the limit are still
// streamed to the client untouched, but their buffered copy is dropped
// and the entry is not stored. Defaults to no limit (0) for backward
// compatibility; that default lets a single oversized response (a
// download, an unbounded stream) hold its bytes in memory until the
// handler returns, so set a cap for any endpoint that can emit large
// payloads.
func ClientWithMaxBodySize(size int) ClientOption {
	return func(c *Client) error {
		if size <= 0 {
			return fmt.Errorf("cache client max body size %d must be greater than 0", size)
		}
		c.maxBodySize = size
		return nil
	}
}

type responseWriter struct {
	http.ResponseWriter
	statusCode  int
	body        bytes.Buffer
	header      http.Header
	maxBodySize int
	exceeded    bool
	wrote       bool
}

func newResponseWriter(w http.ResponseWriter, maxBodySize int) *responseWriter {
	return &responseWriter{
		ResponseWriter: w,
		header:         make(http.Header),
		maxBodySize:    maxBodySize,
	}
}

func (w *responseWriter) Header() http.Header {
	return w.header
}

func (w *responseWriter) WriteHeader(statusCode int) {
	if w.statusCode != 0 {
		return
	}
	w.statusCode = statusCode
	w.wrote = true
	writeHeader(w.ResponseWriter.Header(), w.header)
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if w.statusCode == 0 {
		w.statusCode = http.StatusOK
	}
	w.wrote = true
	if !w.exceeded {
		if w.maxBodySize > 0 && w.body.Len()+len(b) > w.maxBodySize {
			// Stop buffering and free the partially-buffered copy so an
			// oversized response cannot pin the underlying memory until
			// the handler returns.
			w.exceeded = true
			w.body.Reset()
		} else {
			w.body.Write(b)
		}
	}
	writeHeader(w.ResponseWriter.Header(), w.header)
	return w.ResponseWriter.Write(b)
}

func (w *responseWriter) statusCodeValue() int {
	if w.statusCode == 0 {
		return http.StatusOK
	}
	return w.statusCode
}

// writeCapturedResponse copies a captureWriter's recorded response to a
// real http.ResponseWriter. Used to deliver a singleflight leader's
// captured response to the leader and eligible followers.
func writeCapturedResponse(w http.ResponseWriter, cw *captureWriter) {
	dst := w.Header()
	for k, vs := range cw.header {
		if k == cacheStatusCodeHeader {
			continue
		}
		dst[k] = append([]string(nil), vs...)
	}
	if cw.statusCode > 0 {
		w.WriteHeader(cw.statusCode)
	}
	if cw.body.Len() > 0 {
		w.Write(cw.body.Bytes())
	}
}

// captureWriter buffers a handler's response for singleflight. Foreground
// leaders stream oversized responses to spill; background refreshes
// discard oversized bodies.
type captureWriter struct {
	spill       http.ResponseWriter
	header      http.Header
	body        bytes.Buffer
	statusCode  int
	wrote       bool
	maxBodySize int
	exceeded    bool
	// shareable reports whether singleflight followers may reuse this
	// response; see Client.shareableSnapshot.
	shareable bool
}

func newCaptureWriter(maxBodySize int) *captureWriter {
	return &captureWriter{
		header:      make(http.Header),
		maxBodySize: maxBodySize,
	}
}

func (w *captureWriter) Header() http.Header { return w.header }

func (w *captureWriter) WriteHeader(statusCode int) {
	if w.wrote {
		return
	}
	w.statusCode = statusCode
	w.wrote = true
}

func (w *captureWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.statusCode = http.StatusOK
		w.wrote = true
	}
	if w.exceeded {
		if w.spill != nil {
			return w.spill.Write(b)
		}
		return len(b), nil
	}
	if w.maxBodySize > 0 && w.body.Len()+len(b) > w.maxBodySize {
		w.exceeded = true
		if w.spill != nil {
			writeHeader(w.spill.Header(), w.header)
			w.spill.WriteHeader(w.statusCodeValue())
			_, err := w.body.WriteTo(w.spill)
			w.body = bytes.Buffer{}
			if err != nil {
				return 0, err
			}
			return w.spill.Write(b)
		}
		w.body = bytes.Buffer{}
		return len(b), nil
	}
	return w.body.Write(b)
}

func (w *captureWriter) statusCodeValue() int {
	if w.statusCode == 0 {
		return http.StatusOK
	}
	return w.statusCode
}

// singleflightGroup is a minimal in-house re-implementation of the
// "share one execution across N concurrent callers" pattern. It avoids
// pulling golang.org/x/sync as a direct dependency (which would also
// bump the module's minimum Go version) for a 40-line primitive.
type singleflightGroup struct {
	mu sync.Mutex
	m  map[string]*sfCall
}

type sfCall struct {
	done chan struct{}
	val  interface{}
	// dups counts callers that joined this call. Guarded by
	// singleflightGroup.mu; tests read it to know every follower is
	// blocked on done before releasing the leader.
	dups int
}

func (g *singleflightGroup) Do(key string, fn func() interface{}) (interface{}, bool) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*sfCall)
	}
	if call, ok := g.m[key]; ok {
		call.dups++
		g.mu.Unlock()
		<-call.done
		return call.val, true
	}
	call := &sfCall{done: make(chan struct{})}
	g.m[key] = call
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		close(call.done)
		delete(g.m, key)
		g.mu.Unlock()
	}()

	call.val = fn()
	return call.val, false
}
