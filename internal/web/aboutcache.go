package web

import (
	"container/list"
	"sync"
)

// memo is a small LRU keyed by repo dir + commit SHA + kind: commits are immutable, so entries never go stale,
// and the bound keeps memory flat (same idea as the git package's last-commit cache).
type memo[V any] struct {
	mu  sync.Mutex
	ll  *list.List
	m   map[string]*list.Element
	max int
}

type memoEnt[V any] struct {
	k string
	v V
}

func newMemo[V any](max int) *memo[V] {
	return &memo[V]{ll: list.New(), m: map[string]*list.Element{}, max: max}
}

func (c *memo[V]) get(k string) (v V, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, found := c.m[k]; found {
		c.ll.MoveToFront(e)
		return e.Value.(*memoEnt[V]).v, true
	}
	return v, false
}

func (c *memo[V]) put(k string, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[k] = c.ll.PushFront(&memoEnt[V]{k, v})
	for c.ll.Len() > c.max {
		e := c.ll.Back()
		c.ll.Remove(e)
		delete(c.m, e.Value.(*memoEnt[V]).k)
	}
}
