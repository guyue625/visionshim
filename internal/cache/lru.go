// Package cache stores vision descriptions keyed by content, model and prompt.
package cache

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"
)

// HashContent identifies an image. A remote URL identifies the image on its own
// and is used verbatim, because we deliberately never download it.
func HashContent(data []byte, url string) string {
	sum := sha256.New()
	if url != "" {
		sum.Write([]byte("url:"))
		sum.Write([]byte(url))
	} else {
		sum.Write([]byte("data:"))
		sum.Write(data)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// Key combines the content hash with the vision model and prompt fingerprint.
// Model and prompt MUST be part of the key: otherwise a prompt change keeps
// serving descriptions produced by the previous prompt.
func Key(contentHash, model, prompt string) string {
	promptSum := sha256.Sum256([]byte(prompt))
	return contentHash + "|" + model + "|" + hex.EncodeToString(promptSum[:])
}

type entry struct {
	key   string
	value string
}

// LRU is a fixed-capacity, concurrency-safe description cache.
type LRU struct {
	mu         sync.Mutex
	maxEntries int
	order      *list.List               // front = most recently used
	items      map[string]*list.Element // key -> element holding *entry
}

// New returns an LRU holding at most maxEntries descriptions.
func New(maxEntries int) *LRU {
	if maxEntries <= 0 {
		maxEntries = 1
	}
	return &LRU{
		maxEntries: maxEntries,
		order:      list.New(),
		items:      make(map[string]*list.Element, maxEntries),
	}
}

// Get returns the cached description for key, if present.
func (l *LRU) Get(key string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	el, ok := l.items[key]
	if !ok {
		return "", false
	}
	l.order.MoveToFront(el)
	return el.Value.(*entry).value, true
}

// Put stores a description, evicting the least recently used entry if needed.
func (l *LRU) Put(key, value string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if el, ok := l.items[key]; ok {
		el.Value.(*entry).value = value
		l.order.MoveToFront(el)
		return
	}

	l.items[key] = l.order.PushFront(&entry{key: key, value: value})

	for l.order.Len() > l.maxEntries {
		oldest := l.order.Back()
		if oldest == nil {
			return
		}
		l.order.Remove(oldest)
		delete(l.items, oldest.Value.(*entry).key)
	}
}

// Len returns the number of cached descriptions.
func (l *LRU) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.order.Len()
}
