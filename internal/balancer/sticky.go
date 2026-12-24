package balancer

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"iselb/internal/radius"
)

type SessionEntry struct {
	Key       string    `json:"key"`
	Protocol  string    `json:"protocol"`
	KeyType   string    `json:"key_type"`
	BackendID string    `json:"backend_id"`
	ClientIP  string    `json:"client_ip"`
	Username  string    `json:"username,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Packets   uint64    `json:"packets"`
}

type StickyTable struct {
	mu         sync.RWMutex
	entries    map[string]SessionEntry
	radiusTTL  time.Duration
	tacacsTTL  time.Duration
	maxEntries int
}

func NewStickyTable(radiusTTL, tacacsTTL time.Duration, maxEntries int) *StickyTable {
	if radiusTTL <= 0 {
		radiusTTL = 60 * time.Minute
	}
	if tacacsTTL <= 0 {
		tacacsTTL = 30 * time.Minute
	}
	if maxEntries <= 0 {
		maxEntries = 200000
	}
	return &StickyTable{
		entries:    make(map[string]SessionEntry, 1024),
		radiusTTL:  radiusTTL,
		tacacsTTL:  tacacsTTL,
		maxEntries: maxEntries,
	}
}

func (t *StickyTable) ttlFor(protocol string) time.Duration {
	if protocol == ServiceTACACS {
		return t.tacacsTTL
	}
	return t.radiusTTL
}

func compositeKey(protocol, key string) string {
	return protocol + "|" + key
}

func (t *StickyTable) Get(protocol, key string) (SessionEntry, bool) {
	now := time.Now()
	t.mu.RLock()
	e, ok := t.entries[compositeKey(protocol, key)]
	t.mu.RUnlock()
	if !ok || now.After(e.ExpiresAt) {
		return SessionEntry{}, false
	}
	return e, true
}

func (t *StickyTable) Touch(protocol, key, clientIP, username string) SessionEntry {
	now := time.Now()
	ck := compositeKey(protocol, key)
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[ck]
	e.UpdatedAt = now
	e.ExpiresAt = now.Add(t.ttlFor(protocol))
	e.Packets++
	if clientIP != "" {
		e.ClientIP = clientIP
	}
	if username != "" {
		e.Username = username
	}
	t.entries[ck] = e
	return e
}

func (t *StickyTable) Put(protocol, key, keyType, backendID, clientIP, username string) SessionEntry {
	now := time.Now()
	ck := compositeKey(protocol, key)
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.entries) >= t.maxEntries {
		t.evictOldestLocked(now)
	}
	entry := SessionEntry{
		Key:       key,
		Protocol:  protocol,
		KeyType:   keyType,
		BackendID: backendID,
		ClientIP:  clientIP,
		Username:  username,
		CreatedAt: now,
		UpdatedAt: now,
		ExpiresAt: now.Add(t.ttlFor(protocol)),
		Packets:   1,
	}
	t.entries[ck] = entry
	return entry
}

func (t *StickyTable) Merge(entries []SessionEntry) int {
	now := time.Now()
	merged := 0
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, incoming := range entries {
		if now.After(incoming.ExpiresAt) {
			continue
		}
		ck := compositeKey(incoming.Protocol, incoming.Key)
		existing, ok := t.entries[ck]
		if !ok || incoming.UpdatedAt.After(existing.UpdatedAt) {
			if !ok && len(t.entries) >= t.maxEntries {
				t.evictOldestLocked(now)
			}
			t.entries[ck] = incoming
			merged++
		}
	}
	return merged
}

func (t *StickyTable) Delete(protocol, key string) bool {
	ck := compositeKey(protocol, key)
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.entries[ck]; ok {
		delete(t.entries, ck)
		return true
	}
	return false
}

func (t *StickyTable) Clear() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(t.entries)
	t.entries = make(map[string]SessionEntry, 1024)
	return n
}

func (t *StickyTable) AllActive() []SessionEntry {
	now := time.Now()
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]SessionEntry, 0, len(t.entries))
	for _, e := range t.entries {
		if now.Before(e.ExpiresAt) {
			out = append(out, e)
		}
	}
	return out
}

func (t *StickyTable) CountsByProtocol() (radiusCount int, tacacsCount int) {
	now := time.Now()
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, e := range t.entries {
		if now.Before(e.ExpiresAt) {
			if e.Protocol == ServiceTACACS {
				tacacsCount++
			} else {
				radiusCount++
			}
		}
	}
	return radiusCount, tacacsCount
}

func (t *StickyTable) CountByBackend() map[string]int {
	now := time.Now()
	counts := make(map[string]int)
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, e := range t.entries {
		if now.Before(e.ExpiresAt) {
			counts[e.BackendID]++
		}
	}
	return counts
}

// Query searches active sticky sessions matching MAC (in any Cisco format), Client IP, Username, or Backend ID.
func (t *StickyTable) Query(filter string, limit int) []SessionEntry {
	if limit <= 0 {
		limit = 100
	}
	now := time.Now()
	rawFilter := strings.ToLower(strings.TrimSpace(filter))
	normFilter := radius.NormalizeSearchTerm(filter)
	compactFilter := stripMACSeparators(rawFilter)

	t.mu.RLock()
	matched := make([]SessionEntry, 0, min(limit, len(t.entries)))
	for _, e := range t.entries {
		if now.After(e.ExpiresAt) {
			continue
		}
		if rawFilter != "" && !matchesSession(e, rawFilter, normFilter, compactFilter) {
			continue
		}
		matched = append(matched, e)
	}
	t.mu.RUnlock()

	sort.Slice(matched, func(i, j int) bool {
		return matched[i].UpdatedAt.After(matched[j].UpdatedAt)
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched
}

func matchesSession(e SessionEntry, rawFilter, normFilter, compactFilter string) bool {
	keyLower := strings.ToLower(e.Key)
	if strings.Contains(keyLower, rawFilter) ||
		(normFilter != "" && strings.Contains(keyLower, normFilter)) ||
		strings.Contains(strings.ToLower(e.ClientIP), rawFilter) ||
		strings.Contains(strings.ToLower(e.Username), rawFilter) ||
		strings.Contains(strings.ToLower(e.BackendID), rawFilter) ||
		strings.Contains(strings.ToLower(e.Protocol), rawFilter) {
		return true
	}
	// Support partial MAC search across Cisco dot/dash/colon notation (e.g. "0050.56" matching "mac:00:50:56:...").
	if len(compactFilter) >= 4 && isHexString(compactFilter) {
		keyNoPrefix := strings.TrimPrefix(keyLower, "mac:")
		if strings.Contains(stripMACSeparators(keyNoPrefix), compactFilter) {
			return true
		}
	}
	return false
}

func stripMACSeparators(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != ':' && c != '-' && c != '.' && c != ' ' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (t *StickyTable) CleanupExpired() int {
	now := time.Now()
	removed := 0
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.entries {
		if now.After(e.ExpiresAt) {
			delete(t.entries, k)
			removed++
		}
	}
	return removed
}

func (t *StickyTable) StartJanitor(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				t.CleanupExpired()
			}
		}
	}()
}

func (t *StickyTable) evictOldestLocked(now time.Time) {
	// First sweep expired entries.
	for k, e := range t.entries {
		if now.After(e.ExpiresAt) {
			delete(t.entries, k)
		}
	}
	if len(t.entries) < t.maxEntries {
		return
	}
	// Evict oldest single entry.
	var oldestKey string
	var oldestTime time.Time
	first := true
	for k, e := range t.entries {
		if first || e.UpdatedAt.Before(oldestTime) {
			oldestKey = k
			oldestTime = e.UpdatedAt
			first = false
		}
	}
	if !first {
		delete(t.entries, oldestKey)
	}
}
