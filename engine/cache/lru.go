package cache

import (
	"sync"
	"sync/atomic"
)

type CacheItem struct {
	Key             string
	Data            []byte
	ContentType     string
	ContentEncoding string
	ETag            string
	LastModified    string
	Size            int64
}

type lruNode struct {
	key         string
	item        *CacheItem
	prev        *lruNode
	next        *lruNode
	isProtected bool
}

type lruShard struct {
	mu           sync.RWMutex
	maxBytes     int64
	probBytes    int64
	probMaxBytes int64
	protBytes    int64
	protMaxBytes int64
	items        map[string]*lruNode

	probHead *lruNode // dummy sentinel head for probationary list
	probTail *lruNode // dummy sentinel tail for probationary list

	protHead *lruNode // dummy sentinel head for protected list
	protTail *lruNode // dummy sentinel tail for protected list

	cacheTotalBytes *atomic.Int64 // Shared pointer to parent LRUCache.totalBytes for O(1) atomic tracking
}

func (s *lruShard) updateDelta(oldBytes int64) {
	if s.cacheTotalBytes == nil {
		return
	}
	newBytes := s.probBytes + s.protBytes
	delta := newBytes - oldBytes
	if delta != 0 {
		s.cacheTotalBytes.Add(delta)
	}
}

func newLRUShard(maxBytes int64, cacheTotalBytes *atomic.Int64) *lruShard {
	probHead := &lruNode{}
	probTail := &lruNode{}
	probHead.next = probTail
	probTail.prev = probHead

	protHead := &lruNode{}
	protTail := &lruNode{}
	protHead.next = protTail
	protTail.prev = protHead

	s := &lruShard{
		maxBytes:        maxBytes,
		items:           make(map[string]*lruNode),
		probHead:        probHead,
		probTail:        probTail,
		protHead:        protHead,
		protTail:        protTail,
		cacheTotalBytes: cacheTotalBytes,
	}
	s.calcCapacities(maxBytes)
	return s
}

func (s *lruShard) calcCapacities(maxBytes int64) {
	s.maxBytes = maxBytes
	if maxBytes <= 0 {
		s.probMaxBytes = 0
		s.protMaxBytes = 0
		return
	}
	// Segmented LRU: 25% probationary target, 75% protected target
	s.probMaxBytes = maxBytes / 4
	if s.probMaxBytes == 0 {
		s.probMaxBytes = 1
	}
	s.protMaxBytes = maxBytes - s.probMaxBytes
}

func (s *lruShard) removeNode(n *lruNode) {
	if n == nil || n.prev == nil || n.next == nil {
		return
	}
	n.prev.next = n.next
	n.next.prev = n.prev
	n.prev = nil
	n.next = nil
}

func (s *lruShard) probPushFront(n *lruNode) {
	n.next = s.probHead.next
	n.prev = s.probHead
	s.probHead.next.prev = n
	s.probHead.next = n
	n.isProtected = false
}

func (s *lruShard) protPushFront(n *lruNode) {
	n.next = s.protHead.next
	n.prev = s.protHead
	s.protHead.next.prev = n
	s.protHead.next = n
	n.isProtected = true
}

func (s *lruShard) probPopTail() *lruNode {
	if s.probTail.prev == s.probHead {
		return nil
	}
	n := s.probTail.prev
	s.removeNode(n)
	return n
}

func (s *lruShard) protPopTail() *lruNode {
	if s.protTail.prev == s.protHead {
		return nil
	}
	n := s.protTail.prev
	s.removeNode(n)
	return n
}

func (s *lruShard) demoteProtected() {
	for s.protBytes > s.protMaxBytes && s.protTail.prev != s.protHead {
		n := s.protPopTail()
		if n == nil {
			break
		}
		s.protBytes -= n.item.Size
		s.probPushFront(n)
		s.probBytes += n.item.Size
	}
}

func (s *lruShard) evictProbation() {
	// First evict from probationary list to keep total usage <= maxBytes.
	// maxBytes == 0 means zero capacity (evict all), never unlimited.
	for (s.probBytes+s.protBytes > s.maxBytes) && s.probTail.prev != s.probHead {
		n := s.probPopTail()
		if n == nil {
			break
		}
		delete(s.items, n.key)
		s.probBytes -= n.item.Size
	}
	// If probationary is empty and protected alone still exceeds maxBytes:
	for (s.probBytes+s.protBytes > s.maxBytes) && s.protTail.prev != s.protHead {
		n := s.protPopTail()
		if n == nil {
			break
		}
		delete(s.items, n.key)
		s.protBytes -= n.item.Size
	}
}

func (s *lruShard) setMaxBytes(maxBytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldBytes := s.probBytes + s.protBytes
	s.calcCapacities(maxBytes)
	if maxBytes <= 0 {
		if len(s.items) > 0 || oldBytes > 0 {
			s.resetLocked()
			s.updateDelta(oldBytes)
		}
		return
	}
	s.demoteProtected()
	s.evictProbation()
	s.updateDelta(oldBytes)
}

func (s *lruShard) get(key string) (*CacheItem, bool) {
	// Fast read-lock path: misses, already-at-head Protected hits, and Protected
	// hits when the Protected segment has ample headroom (no eviction pressure)
	// avoid exclusive write-lock contention under high HTTP/2 concurrency.
	s.mu.RLock()
	node, ok := s.items[key]
	if !ok {
		s.mu.RUnlock()
		return nil, false
	}
	if node.isProtected && (s.protHead.next == node || (s.protMaxBytes > 0 && s.protBytes <= s.protMaxBytes/2)) {
		item := node.item
		s.mu.RUnlock()
		return item, true
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	if node, ok := s.items[key]; ok {
		if node.isProtected {
			if s.protHead.next != node {
				s.removeNode(node)
				s.protPushFront(node)
			}
		} else {
			oldBytes := s.probBytes + s.protBytes
			// Second access / hit: Promote from Probationary to Protected
			s.removeNode(node)
			s.probBytes -= node.item.Size
			s.protPushFront(node)
			s.protBytes += node.item.Size

			s.demoteProtected()
			s.evictProbation()
			s.updateDelta(oldBytes)
		}
		return node.item, true
	}
	return nil, false
}

func (s *lruShard) peek(key string) (*CacheItem, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if node, ok := s.items[key]; ok {
		return node.item, true
	}
	return nil, false
}

func (s *lruShard) contains(key string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.items[key]
	return ok
}

func (s *lruShard) isProtected(key string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if node, ok := s.items[key]; ok {
		return node.isProtected
	}
	return false
}

func (s *lruShard) set(key string, item *CacheItem, isProtected bool) {
	if item == nil || (len(item.Data) == 0 && item.Size > 0) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	oldBytes := s.probBytes + s.protBytes
	defer s.updateDelta(oldBytes)

	item.Size = int64(len(item.Data))
	if s.maxBytes <= 0 || item.Size > s.maxBytes {
		if node, ok := s.items[key]; ok {
			s.removeNode(node)
			delete(s.items, key)
			if node.isProtected {
				s.protBytes -= node.item.Size
			} else {
				s.probBytes -= node.item.Size
			}
		}
		return
	}

	if node, ok := s.items[key]; ok {
		if node.isProtected || isProtected {
			s.removeNode(node)
			if node.isProtected {
				s.protBytes -= node.item.Size
			} else {
				s.probBytes -= node.item.Size
			}
			node.item = item
			s.protPushFront(node)
			s.protBytes += item.Size
			s.demoteProtected()
			s.evictProbation()
		} else {
			// Remains in probation:
			s.probBytes -= node.item.Size
			node.item = item
			s.probBytes += item.Size
			if s.probHead.next != node {
				s.removeNode(node)
				s.probPushFront(node)
			}
			s.evictProbation()
		}
		return
	}

	// New entry:
	node := &lruNode{key: key, item: item}
	s.items[key] = node
	if isProtected {
		s.protPushFront(node)
		s.protBytes += item.Size
		s.demoteProtected()
		s.evictProbation()
	} else {
		s.probPushFront(node)
		s.probBytes += item.Size
		s.evictProbation()
	}
}

func (s *lruShard) delete(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if node, ok := s.items[key]; ok {
		s.removeNode(node)
		delete(s.items, key)
		if node.isProtected {
			s.protBytes -= node.item.Size
		} else {
			s.probBytes -= node.item.Size
		}
		if s.cacheTotalBytes != nil {
			s.cacheTotalBytes.Add(-node.item.Size)
		}
		return true
	}
	return false
}

func (s *lruShard) resetLocked() {
	s.items = make(map[string]*lruNode)
	s.probHead.next = s.probTail
	s.probTail.prev = s.probHead
	s.protHead.next = s.protTail
	s.protTail.prev = s.protHead
	s.probBytes = 0
	s.protBytes = 0
}

func (s *lruShard) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldBytes := s.probBytes + s.protBytes
	s.resetLocked()
	if s.cacheTotalBytes != nil && oldBytes > 0 {
		s.cacheTotalBytes.Add(-oldBytes)
	}
}

func (s *lruShard) stats() (int, int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.items), s.probBytes + s.protBytes
}

const defaultNumShards = 16

type LRUCache struct {
	shards     []*lruShard
	mask       uint32
	maxBytes   int64
	numShards  int
	totalBytes atomic.Int64
	resizeMu   sync.Mutex
}

func fnv32(key string) uint32 {
	var hash uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= 16777619
	}
	return hash
}

func NewLRUCache(maxBytes int64) *LRUCache {
	if maxBytes < 0 {
		maxBytes = 0
	}
	numShards := 1
	if maxBytes >= 1024*1024 {
		numShards = defaultNumShards
	}

	c := &LRUCache{
		mask:      uint32(numShards - 1),
		numShards: numShards,
	}
	atomic.StoreInt64(&c.maxBytes, maxBytes)

	shards := make([]*lruShard, numShards)
	perShard := maxBytes
	if numShards > 1 {
		perShard = maxBytes / int64(numShards)
	}

	for i := 0; i < numShards; i++ {
		shards[i] = newLRUShard(perShard, &c.totalBytes)
	}
	c.shards = shards

	return c
}

func (c *LRUCache) getShard(key string) *lruShard {
	if c.numShards == 1 {
		return c.shards[0]
	}
	idx := fnv32(key) & c.mask
	return c.shards[idx]
}

func (c *LRUCache) SetMaxBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	c.resizeMu.Lock()
	defer c.resizeMu.Unlock()

	atomic.StoreInt64(&c.maxBytes, maxBytes)
	perShard := maxBytes
	if c.numShards > 1 {
		perShard = maxBytes / int64(c.numShards)
	}
	for _, s := range c.shards {
		s.setMaxBytes(perShard)
	}
}

func (c *LRUCache) Get(key string) (*CacheItem, bool) {
	return c.getShard(key).get(key)
}

func (c *LRUCache) Peek(key string) (*CacheItem, bool) {
	return c.getShard(key).peek(key)
}

func (c *LRUCache) Contains(key string) bool {
	return c.getShard(key).contains(key)
}

func (c *LRUCache) IsProtected(key string) bool {
	return c.getShard(key).isProtected(key)
}

func (c *LRUCache) Set(key string, item *CacheItem) {
	c.getShard(key).set(key, item, true)
}

func (c *LRUCache) SetProbation(key string, item *CacheItem) {
	c.getShard(key).set(key, item, false)
}

func (c *LRUCache) Delete(key string) bool {
	return c.getShard(key).delete(key)
}

func (c *LRUCache) Clear() {
	if c == nil {
		return
	}
	// Lock all shards in strict ascending order (0 -> N-1) to block concurrent
	// mutations and prevent partial-clear races.
	for _, shard := range c.shards {
		shard.mu.Lock()
	}
	defer func() {
		for i := len(c.shards) - 1; i >= 0; i-- {
			c.shards[i].mu.Unlock()
		}
	}()

	for _, shard := range c.shards {
		shard.resetLocked()
	}
	c.totalBytes.Store(0)
}

func (c *LRUCache) TotalBytes() int64 {
	if c == nil {
		return 0
	}
	t := c.totalBytes.Load()
	if t < 0 {
		return 0
	}
	return t
}

func (c *LRUCache) MaxBytes() int64 {
	if c == nil {
		return 0
	}
	return atomic.LoadInt64(&c.maxBytes)
}

func (c *LRUCache) Stats() (int, int64) {
	var totalItems int
	for _, shard := range c.shards {
		items, _ := shard.stats()
		totalItems += items
	}
	return totalItems, c.TotalBytes()
}
