package cache

import (
	"sync"
	"testing"
)

func TestKeyVariesByModelAndPrompt(t *testing.T) {
	h := HashContent([]byte("image-bytes"), "")

	base := Key(h, "gemini-3.5-flash", "describe this")
	otherModel := Key(h, "gpt-4o", "describe this")
	otherPrompt := Key(h, "gemini-3.5-flash", "transcribe everything")

	if base == otherModel {
		t.Error("changing the vision model must change the key")
	}
	if base == otherPrompt {
		t.Error("changing the prompt must change the key")
	}
	if base != Key(h, "gemini-3.5-flash", "describe this") {
		t.Error("same inputs must produce the same key")
	}
}

func TestHashContent(t *testing.T) {
	if HashContent([]byte("a"), "") == HashContent([]byte("b"), "") {
		t.Error("different bytes must hash differently")
	}
	if HashContent(nil, "http://x/1.png") == HashContent(nil, "http://x/2.png") {
		t.Error("different URLs must hash differently")
	}
	// A URL identifies the image; we do not fetch it, so the URL wins.
	if HashContent(nil, "http://x/1.png") != HashContent([]byte("ignored"), "http://x/1.png") {
		t.Error("when a URL is present it must determine the hash")
	}
}

func TestLRUGetPut(t *testing.T) {
	c := New(2)
	if _, ok := c.Get("missing"); ok {
		t.Error("empty cache must miss")
	}
	c.Put("a", "desc-a")
	got, ok := c.Get("a")
	if !ok || got != "desc-a" {
		t.Errorf("Get(a) = %q, %v; want desc-a, true", got, ok)
	}
}

func TestLRUEvictsOldest(t *testing.T) {
	c := New(2)
	c.Put("a", "1")
	c.Put("b", "2")
	c.Put("c", "3") // evicts "a"

	if _, ok := c.Get("a"); ok {
		t.Error("a should have been evicted")
	}
	if _, ok := c.Get("b"); !ok {
		t.Error("b should still be present")
	}
	if _, ok := c.Get("c"); !ok {
		t.Error("c should be present")
	}
}

func TestLRUGetRefreshesRecency(t *testing.T) {
	c := New(2)
	c.Put("a", "1")
	c.Put("b", "2")
	c.Get("a")      // "a" is now the most recently used
	c.Put("c", "3") // so "b" is the one evicted

	if _, ok := c.Get("b"); ok {
		t.Error("b should have been evicted after a was refreshed")
	}
	if _, ok := c.Get("a"); !ok {
		t.Error("a should have survived")
	}
}

func TestLRUPutOverwrites(t *testing.T) {
	c := New(2)
	c.Put("a", "old")
	c.Put("a", "new")
	if got, _ := c.Get("a"); got != "new" {
		t.Errorf("Get(a) = %q, want new", got)
	}
	if c.Len() != 1 {
		t.Errorf("Len() = %d, want 1", c.Len())
	}
}

func TestLRUConcurrent(t *testing.T) {
	c := New(64)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			key := Key(HashContent([]byte{byte(n)}, ""), "m", "p")
			c.Put(key, "value")
			c.Get(key)
		}(i)
	}
	wg.Wait()
}
