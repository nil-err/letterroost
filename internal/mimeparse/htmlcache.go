package mimeparse

import (
	"container/list"
	"io"
	"sync"
)

const (
	// DefaultHTMLCacheCapacity is the default bounded LRU size for on-demand parsed HTML bodies.
	DefaultHTMLCacheCapacity = 32
	// DefaultHTMLCacheMaxEntryBytes caps any single cached HTML entry to prevent memory spikes.
	DefaultHTMLCacheMaxEntryBytes = 4 * 1024 * 1024
)

type htmlCacheItem struct {
	key  string
	html string
}

// HTMLBodyCache is a concurrency-safe bounded LRU cache for HTML email bodies parsed
// on demand from immutable .eml archive files.
type HTMLBodyCache struct {
	mu            sync.Mutex
	capacity      int
	maxEntryBytes int
	order         *list.List
	entries       map[string]*list.Element
}

// NewHTMLBodyCache creates a bounded LRU cache holding at most capacity parsed HTML bodies.
func NewHTMLBodyCache(capacity int) *HTMLBodyCache {
	if capacity <= 0 {
		capacity = DefaultHTMLCacheCapacity
	}
	return &HTMLBodyCache{
		capacity:      capacity,
		maxEntryBytes: DefaultHTMLCacheMaxEntryBytes,
		order:         list.New(),
		entries:       make(map[string]*list.Element, capacity),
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

// GetOrLoad returns the cached HTML body for key or calls loader outside the mutex and caches the result.
func (c *HTMLBodyCache) GetOrLoad(key string, loader func() (string, error)) (string, error) {
	if val, ok := c.Get(key); ok {
		return val, nil
	}
	val, err := loader()
	if err != nil {
		return "", err
	}
	c.Put(key, val)
	return val, nil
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

// ParseHTMLBody extracts the HTML body parts from an RFC 5322 stream on demand.
func ParseHTMLBody(r io.Reader) string {
	if r == nil {
		return ""
	}
	return Parse(r).HTMLBody
}
