package network

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"
)

// blobStore keeps redacted bodies in memory, keyed by the sha256 of their
// bytes (identical bodies are stored once), within a byte cap. The least
// recently used body goes first when the cap is reached.
type blobStore struct {
	mu      sync.Mutex
	max     int64
	bytes   int64
	items   map[string]*list.Element
	lru     *list.List // front = most recent
	evicted uint64
}

type blob struct {
	sha  string
	data []byte
}

func newBlobStore(max int64) *blobStore {
	return &blobStore{max: max, items: map[string]*list.Element{}, lru: list.New()}
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// put stores data and returns its sha256. ok is false when data alone is
// larger than the cap.
func (s *blobStore) put(data []byte) (sha string, ok bool) {
	sha = shaHex(data)
	if int64(len(data)) > s.max {
		return sha, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, found := s.items[sha]; found {
		s.lru.MoveToFront(el)
		return sha, true
	}
	el := s.lru.PushFront(&blob{sha: sha, data: data})
	s.items[sha] = el
	s.bytes += int64(len(data))
	for s.bytes > s.max {
		last := s.lru.Back()
		if last == nil || last == el {
			break
		}
		s.removeLocked(last)
		s.evicted++
	}
	return sha, true
}

// get returns the bytes for sha. The returned slice must not be modified.
func (s *blobStore) get(sha string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[sha]
	if !ok {
		return nil, false
	}
	s.lru.MoveToFront(el)
	return el.Value.(*blob).data, true
}

// peek is get without touching the LRU order (for searches).
func (s *blobStore) peek(sha string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[sha]
	if !ok {
		return nil, false
	}
	return el.Value.(*blob).data, true
}

func (s *blobStore) removeLocked(el *list.Element) {
	b := el.Value.(*blob)
	s.lru.Remove(el)
	delete(s.items, b.sha)
	s.bytes -= int64(len(b.data))
}

func (s *blobStore) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = map[string]*list.Element{}
	s.lru.Init()
	s.bytes = 0
}

func (s *blobStore) stats() (count int, bytes int64, evicted uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items), s.bytes, s.evicted
}
