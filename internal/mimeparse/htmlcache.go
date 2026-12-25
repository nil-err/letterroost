package mimeparse

import (
	"container/list"
	"io"
	"strings"
	"sync"
)

const (
	// DefaultHTMLCacheCapacity is the default bounded LRU size for on-demand parsed HTML bodies.
	DefaultHTMLCacheCapacity = 32
	// DefaultHTMLCacheMaxEntryBytes caps any single cached HTML entry to prevent memory spikes.
	DefaultHTMLCacheMaxEntryBytes = 4 * 1024 * 1024
	// DefaultHTMLParseConcurrency limits concurrent on-demand .eml HTML parses across distinct keys.
	DefaultHTMLParseConcurrency = 4
)

var defaultHTMLBodyCache = NewHTMLBodyCache(DefaultHTMLCacheCapacity)

// DefaultHTMLBodyCache returns the process-wide shared HTMLBodyCache fallback used when a
// caller does not inject an explicit cache instance.
func DefaultHTMLBodyCache() *HTMLBodyCache {
	return defaultHTMLBodyCache
}

// ArchiveCacheKey constructs the canonical cache/singleflight key for an immutable .eml archive.
func ArchiveCacheKey(archiveRelPath, contentSHA256 string) string {
	rel := strings.TrimSpace(archiveRelPath)
	if rel == "" {
		return ""
	}
	return rel + "|" + strings.TrimSpace(contentSHA256)
}

type htmlCacheItem struct {
	key  string
	html string
}

type htmlInflightCall struct {
	done chan struct{}
	val  string
	err  error
}

// HTMLBodyCache is a concurrency-safe bounded LRU cache for HTML email bodies parsed
// on demand from immutable .eml archive files. Concurrent misses for the same key are
// coalesced via singleflight, and distinct-key parses are bounded by a concurrency semaphore.
type HTMLBodyCache struct {
	mu            sync.Mutex
	capacity      int
	maxEntryBytes int
	order         *list.List
	entries       map[string]*list.Element
	inflight      map[string]*htmlInflightCall
	parseSem      chan struct{}
}

// NewHTMLBodyCache creates a bounded LRU cache holding at most capacity parsed HTML bodies
// with default parse concurrency limits.
func NewHTMLBodyCache(capacity int) *HTMLBodyCache {
	return NewHTMLBodyCacheWithConcurrency(capacity, DefaultHTMLParseConcurrency)
}

// NewHTMLBodyCacheWithConcurrency creates a bounded LRU cache with explicit maxConcurrent parses.
func NewHTMLBodyCacheWithConcurrency(capacity, maxConcurrent int) *HTMLBodyCache {
	if capacity <= 0 {
		capacity = DefaultHTMLCacheCapacity
	}
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultHTMLParseConcurrency
	}
	return &HTMLBodyCache{
		capacity:      capacity,
		maxEntryBytes: DefaultHTMLCacheMaxEntryBytes,
		order:         list.New(),
		entries:       make(map[string]*list.Element, capacity),
		inflight:      make(map[string]*htmlInflightCall),
		parseSem:      make(chan struct{}, maxConcurrent),
	}
}

// Get retrieves a cached HTML body and promotes it to most-recently-used.
func (c *HTMLBodyCache) Get(key string) (string, bool) {
	if c == nil || key == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*htmlCacheItem).html, true
	}
	return "", false
}

// Put stores a parsed HTML body in the LRU cache if within entry size bounds.
func (c *HTMLBodyCache) Put(key, html string) {
	if c == nil || key == "" || len(html) > c.maxEntryBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(key, html)
}

func (c *HTMLBodyCache) putLocked(key, html string) {
	if len(html) > c.maxEntryBytes {
		return
	}
	if elem, ok := c.entries[key]; ok {
		elem.Value.(*htmlCacheItem).html = html
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&htmlCacheItem{key: key, html: html})
	c.entries[key] = elem
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*htmlCacheItem).key)
	}
}

// GetOrLoad returns the cached HTML body for key, coalescing concurrent misses on the same key
// (singleflight) and bounding concurrent distinct-key parses via the cache semaphore.
func (c *HTMLBodyCache) GetOrLoad(key string, loader func() (string, error)) (string, error) {
	if c == nil || key == "" {
		return loader()
	}

	c.mu.Lock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		val := elem.Value.(*htmlCacheItem).html
		c.mu.Unlock()
		return val, nil
	}
	if call, waiting := c.inflight[key]; waiting {
		c.mu.Unlock()
		<-call.done
		return call.val, call.err
	}
	call := &htmlInflightCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.inflight, key)
		if call.err == nil {
			c.putLocked(key, call.val)
		}
		c.mu.Unlock()
		close(call.done)
	}()

	// Acquire bounded parse concurrency slot outside cache mutex.
	c.parseSem <- struct{}{}
	defer func() { <-c.parseSem }()

	call.val, call.err = loader()
	return call.val, call.err
}

// Len returns the current number of cached entries.
func (c *HTMLBodyCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// ParseHTMLBody extracts the HTML body parts from an RFC 5322 stream on demand,
// bounded by the message-wide HTML output byte budget.
func ParseHTMLBody(r io.Reader) string {
	if r == nil {
		return ""
	}
	return Parse(r).HTMLBody
}
