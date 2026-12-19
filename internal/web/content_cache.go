package web

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

type contentKey struct{ site, book, id, url, title string }
type webContentCache struct {
	books    contentCache[*model.Book]
	chapters contentCache[model.Chapter]
}

func newWebContentCache() *webContentCache { return &webContentCache{} }

type contentCache[T any] struct {
	mu      sync.Mutex
	entries map[contentKey]*contentEntry[T]
}

type contentEntry[T any] struct {
	done    chan struct{}
	value   T
	err     error
	expires time.Time
}

// Look up and register a miss under one lock. A waiter can leave without
// canceling the owner. Replacing the service cache cannot strand waiters.
func (c *contentCache[T]) load(ctx context.Context, key contentKey, ttl time.Duration, fetch func() (T, error)) (T, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[contentKey]*contentEntry[T])
	}
	if e := c.entries[key]; e != nil && (e.expires.IsZero() || time.Now().Before(e.expires)) {
		c.mu.Unlock()
		select {
		case <-e.done:
			return e.value, e.err
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
	}

	e := &contentEntry[T]{done: make(chan struct{}), err: errors.New("fetch interrupted")}
	c.entries[key] = e
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		close(e.done)
		if e.err != nil || ttl <= 0 {
			delete(c.entries, key)
			return
		}
		e.expires = time.Now().Add(ttl)
		// Do not evict in-flight calls. Bound completed entries even when
		// the user never revisits a previously read chapter.
		if len(c.entries) > 256 {
			oldest := key
			for k, item := range c.entries {
				if !item.expires.IsZero() && item.expires.Before(c.entries[oldest].expires) {
					oldest = k
				}
			}
			delete(c.entries, oldest)
		}
	}()
	e.value, e.err = fetch()
	return e.value, e.err
}
