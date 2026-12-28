package cache

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gbf-proxy/config"
)

// MaxDiskDirectReadSize is the threshold (2MB) for RAM SLRU admission on disk hits.
// Disk cache hits of any size are read fully into memory for fast direct response,
// but only assets <= MaxDiskDirectReadSize are admitted into the RAM SLRU probation segment
// to protect RAM cache capacity from being dominated by large objects.
const MaxDiskDirectReadSize = 2 * 1024 * 1024

// CurrentTextValidationLevel marks cache metadata written after NUL-byte text asset
// validation was added. Legacy .ext files (ValidationLevel == 0) remain trusted for
// binary assets, while text assets (.js/.css/.json) re-validate once on read.
const CurrentTextValidationLevel = 2

func isDiskMetaTrustworthy(cleanKey string, verified, textValidated bool) bool {
	if !verified {
		return false
	}
	if textValidated {
		return true
	}
	return !hasTextAssetExtension(cleanKey)
}

// diskMeta represents the persisted metadata stored in .ext files.
// It maintains backward compatibility with Version 1 metadata schemas.
type diskMeta struct {
	Namespace         string `json:"ns,omitempty"`
	LastModified      string `json:"LastModified,omitempty"`
	ETag              string `json:"ETag,omitempty"`
	AccessTime        int64  `json:"at,omitempty"`
	ContentEncoding   string `json:"ce,omitempty"`
	ContentType       string `json:"ct,omitempty"`
	Version           int    `json:"v"`
	// Verified indicates that the cache item has previously passed this project's
	// cache content validation (IsValidCacheContent) and its physical file size and
	// mtime have not changed since.
	// NOTE: This represents operational validity within the project cache lifecycle;
	// it is NOT a cryptographic proof of integrity or absolute tamper-resistance.
	Verified          bool   `json:"verified,omitempty"`
	ValidationLevel   int    `json:"vl,omitempty"`
	Size              int64  `json:"size,omitempty"`
	MTimeNano         int64  `json:"mtime,omitempty"`
	LegacyMTimeNano   int64  `json:"mtime_nano,omitempty"`
	LegacyContentType string `json:"ContentType,omitempty"`
}

type persistTask struct {
	ns         string
	cleanKey   string
	filePath   string
	headers    map[string]string
	data       []byte
	extOnly    bool
	extMeta    diskMeta
	generation uint64
	token      opToken
}

type Manager struct {
	mu                 sync.RWMutex
	cacheBase          string
	ramCache           *LRUCache
	ramBudget          *RAMBudget
	residentPool       *ResidentPool
	sf                 *SingleFlight
	missingShards      [missingCacheShardCount]missingCacheShard
	diskMetaShards     [diskMetaShardCount]diskMetaShard
	knownDirs          [knownDirShardCount]knownDirShard
	tokenShards        [tokenShardCount]tokenShard
	tempTokensMu       sync.Mutex
	tempTokens         map[string]opToken
	snapshotMu         sync.RWMutex
	lastSnapshot       *BreakdownSnapshot
	activeScanSnapshot *BreakdownSnapshot
	snapshotSeq        atomic.Uint64
	persistQueue       chan *persistTask
	stopPersist        chan struct{}
	persistDone        chan struct{}
	stopOnce           sync.Once
	persistMu          sync.RWMutex
	generation         uint64
	ramEnabled         atomic.Bool
	autoRepair         atomic.Bool
	beforeClearHook           func(relPath string)
	beforeUnlinkHook          func(targetPath string)
	metaIndexLoadMu           sync.Mutex
	metaIndexLoadDone         chan struct{}
	metaIndexSaveMu           sync.Mutex
	metaIndexDirty            atomic.Bool
	metaIndexLoaded           atomic.Bool
	metaIndexComplete         atomic.Bool
	metaWritesSinceFlush      atomic.Int64
	metaLastFlushUnixNano     atomic.Int64
	metaPeriodicFlushInFlight atomic.Bool
	metaBackfillStarted       atomic.Bool
	metaBackfillWg            sync.WaitGroup
	persistDrops              atomic.Int64
	ceBodyProbes              atomic.Int64
}

func (m *Manager) SetBeforeClearAllRemoveHookForTest(hook func(relPath string)) {
	m.beforeClearHook = hook
}

func (m *Manager) SetBeforeUnlinkHookForTest(hook func(targetPath string)) {
	m.beforeUnlinkHook = hook
}

var mimeFallbacks = map[string]string{
	".js":    "application/javascript",
	".css":   "text/css",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".webp":  "image/webp",
	".gif":   "image/gif",
	".svg":   "image/svg+xml",
	".mp3":   "audio/mpeg",
	".wav":   "audio/wav",
	".ogg":   "audio/ogg",
	".m4a":   "audio/mp4",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",
	".json":  "application/json",
	".wasm":  "application/wasm",
}

func resolveContentType(ct, filePath string) string {
	if ct != "" {
		return ct
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	if fb, ok := mimeFallbacks[ext]; ok {
		return fb
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

const (
	defaultPersistWorkers  = 4
	missingCacheShardCount = 16
	diskMetaShardCount     = 16
	diskMetaShardMaxItems  = 16384
	knownDirShardCount     = 16
	knownDirShardMaxItems  = 1024
)

type knownDirShard struct {
	mu   sync.RWMutex
	dirs map[string]struct{}
}

func (m *Manager) initKnownDirShards() {
	for i := range m.knownDirs {
		m.knownDirs[i].dirs = make(map[string]struct{})
	}
}

func (m *Manager) knownDirShard(dir string) *knownDirShard {
	return &m.knownDirs[int(fnv32(dir)&(knownDirShardCount-1))]
}

func (m *Manager) clearKnownDirs() {
	for i := range m.knownDirs {
		shard := &m.knownDirs[i]
		shard.mu.Lock()
		shard.dirs = make(map[string]struct{})
		shard.mu.Unlock()
	}
}

func (m *Manager) invalidateKnownDir(dir string) {
	shard := m.knownDirShard(dir)
	shard.mu.Lock()
	delete(shard.dirs, dir)
	shard.mu.Unlock()
}

func (m *Manager) ensureDirCached(dir string) error {
	shard := m.knownDirShard(dir)
	shard.mu.RLock()
	_, ok := shard.dirs[dir]
	shard.mu.RUnlock()
	if ok {
		return nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	shard.mu.Lock()
	if shard.dirs == nil || len(shard.dirs) >= knownDirShardMaxItems {
		shard.dirs = make(map[string]struct{})
	}
	shard.dirs[dir] = struct{}{}
	shard.mu.Unlock()
	return nil
}

type diskMetaEntry struct {
	namespace       string
	mtimeNano       int64
	size            int64
	accessTime      int64
	contentType     string
	contentEncoding string
	etag            string
	lastModified    string
	exists          bool
	hasMeta         bool
	verified        bool
	textValidated   bool
	ceChecked       bool
}

func isDiskFileOwnedByNamespace(ns, cleanKey string, extMeta diskMeta, hasExt bool) bool {
	normNS := sanitizeNamespace(ns)
	if hasExt && extMeta.Namespace != "" {
		return sanitizeNamespace(extMeta.Namespace) == normNS
	}
	if normNS == "gbf" && (cleanKey == "hosts" || strings.HasPrefix(cleanKey, "hosts/")) {
		return false
	}
	return true
}

func checkDiskFileOwnership(ns, cleanKey, filePath string) bool {
	metaBytes, err := os.ReadFile(filePath + ".ext")
	if err != nil {
		return isDiskFileOwnedByNamespace(ns, cleanKey, diskMeta{}, false)
	}
	meta, ok := parseExtFile(metaBytes)
	return isDiskFileOwnedByNamespace(ns, cleanKey, meta, ok)
}

type diskMetaShard struct {
	mu    sync.RWMutex
	items map[string]diskMetaEntry
}

func (m *Manager) initDiskMetaShards() {
	for i := range m.diskMetaShards {
		m.diskMetaShards[i].items = make(map[string]diskMetaEntry)
	}
}

func (m *Manager) diskMetaShard(key string) *diskMetaShard {
	return &m.diskMetaShards[int(fnv32(key)&(diskMetaShardCount-1))]
}

func (m *Manager) getDiskMeta(key string) (diskMetaEntry, bool) {
	shard := m.diskMetaShard(key)
	shard.mu.RLock()
	entry, ok := shard.items[key]
	shard.mu.RUnlock()
	return entry, ok
}

func (m *Manager) recordDiskPresence(key string, mtimeNano int64, size int64) {
	shard := m.diskMetaShard(key)
	shard.mu.RLock()
	if entry, ok := shard.items[key]; ok && entry.exists && entry.mtimeNano == mtimeNano && entry.size == size {
		shard.mu.RUnlock()
		return
	}
	shard.mu.RUnlock()

	shard.mu.Lock()
	if entry, ok := shard.items[key]; ok {
		if entry.mtimeNano != mtimeNano || entry.size != size {
			entry.hasMeta = false
			entry.contentType = ""
			entry.contentEncoding = ""
			entry.etag = ""
			entry.lastModified = ""
			entry.verified = false
			entry.textValidated = false
			entry.ceChecked = false
		}
		entry.exists = true
		entry.mtimeNano = mtimeNano
		entry.size = size
		shard.items[key] = entry
	} else {
		shard.items[key] = diskMetaEntry{
			mtimeNano: mtimeNano,
			size:      size,
			exists:    true,
			hasMeta:   false,
			verified:  false,
		}
		if len(shard.items) > diskMetaShardMaxItems {
			count := 0
			for k := range shard.items {
				delete(shard.items, k)
				count++
				if count >= 2048 {
					break
				}
			}
		}
	}
	shard.mu.Unlock()
}

func (m *Manager) setDiskMeta(key string, entry diskMetaEntry) {
	if entry.accessTime == 0 && entry.hasMeta {
		entry.accessTime = time.Now().Unix()
	}
	shard := m.diskMetaShard(key)
	shard.mu.Lock()
	entry.exists = true
	shard.items[key] = entry
	if len(shard.items) > diskMetaShardMaxItems {
		count := 0
		for k := range shard.items {
			delete(shard.items, k)
			count++
			if count >= 2048 {
				break
			}
		}
	}
	shard.mu.Unlock()
	if entry.hasMeta {
		m.markMetaIndexDirty()
	}
}

func (m *Manager) deleteDiskMeta(key string) {
	shard := m.diskMetaShard(key)
	shard.mu.Lock()
	_, existed := shard.items[key]
	delete(shard.items, key)
	shard.mu.Unlock()
	if existed {
		m.metaIndexDirty.Store(true)
	}
}

func (m *Manager) markDiskMetaProbed(key string, mtimeNano, size int64, ce string, ceChecked, textValidated bool) {
	shard := m.diskMetaShard(key)
	shard.mu.Lock()
	if cur, exists := shard.items[key]; exists && cur.hasMeta && cur.mtimeNano == mtimeNano && cur.size == size {
		changed := false
		if ceChecked && (!cur.ceChecked || cur.contentEncoding != ce) {
			cur.contentEncoding = ce
			cur.ceChecked = true
			changed = true
		}
		if textValidated && !cur.textValidated {
			cur.textValidated = true
			changed = true
		}
		shard.items[key] = cur
		shard.mu.Unlock()
		if changed {
			m.metaIndexDirty.Store(true)
		}
		return
	}
	shard.mu.Unlock()
}

func (m *Manager) clearConflictingPhysicalPathState(ns, cleanKey string) {
	normNS := sanitizeNamespace(ns)
	if normNS == "gbf" && strings.HasPrefix(cleanKey, "hosts/") {
		parts := strings.SplitN(cleanKey, "/", 3)
		if len(parts) == 3 && parts[1] != "" && parts[2] != "" {
			subNS := sanitizeNamespace(parts[1])
			subKey := normalizeCleanKey(parts[2])
			if subKey != "" {
				otherRAMKey := makeRAMKey(subNS, subKey)
				m.deleteDiskMeta(otherRAMKey)
				m.deleteDiskMeta(subNS + "/" + subKey)
			}
		}
	} else if normNS != "gbf" {
		gbfHostsKey := "hosts/" + normNS + "/" + cleanKey
		m.deleteDiskMeta(makeRAMKey("gbf", gbfHostsKey))
	}
}

func (m *Manager) clearDiskMeta() {
	for i := range m.diskMetaShards {
		shard := &m.diskMetaShards[i]
		shard.mu.Lock()
		shard.items = make(map[string]diskMetaEntry)
		shard.mu.Unlock()
	}
}

func parseExtFile(metaBytes []byte) (diskMeta, bool) {
	var meta diskMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil || meta.Version != 1 {
		return meta, false
	}
	if meta.ContentType == "" && meta.LegacyContentType != "" {
		meta.ContentType = meta.LegacyContentType
	}
	if meta.MTimeNano == 0 && meta.LegacyMTimeNano != 0 {
		meta.MTimeNano = meta.LegacyMTimeNano
	}
	return meta, true
}

func writeDiskExtFile(filePath string, meta diskMeta) error {
	meta.Version = 1
	metaBytes, err := json.Marshal(&meta)
	if err != nil {
		return err
	}
	extPath := filePath + ".ext"
	pid := os.Getpid()
	ts := time.Now().UnixNano()
	seq := tmpFileSeq.Add(1)
	tmpExtPath := fmt.Sprintf("%s.tmp.%d.%d.%d", extPath, pid, ts, seq)
	if err := os.WriteFile(tmpExtPath, metaBytes, 0644); err != nil {
		return err
	}
	if err := renameWithRetry(tmpExtPath, extPath, 3); err != nil {
		_ = os.Remove(tmpExtPath)
		return err
	}
	return nil
}

type missingCacheShard struct {
	mu    sync.RWMutex
	items map[string]struct{}
}

func (m *Manager) initMissingCacheShards() {
	for i := range m.missingShards {
		m.missingShards[i].items = make(map[string]struct{})
	}
}

func (m *Manager) missingShard(key string) *missingCacheShard {
	return &m.missingShards[int(fnv32(key)&(missingCacheShardCount-1))]
}

func (m *Manager) isMissing(key string) bool {
	shard := m.missingShard(key)
	shard.mu.RLock()
	_, ok := shard.items[key]
	shard.mu.RUnlock()
	return ok
}

func (m *Manager) clearMissing() {
	for i := range m.missingShards {
		shard := &m.missingShards[i]
		shard.mu.Lock()
		shard.items = make(map[string]struct{})
		shard.mu.Unlock()
	}
}

var tmpFileSeq atomic.Int64

func NewManager(cacheBase string, ramMaxMB int) *Manager {
	if ramMaxMB <= 0 {
		ramMaxMB = 256
	}
	ramCache := NewLRUCache(int64(ramMaxMB) * 1024 * 1024)
	budget := NewRAMBudget(int64(ramMaxMB)*1024*1024, ramCache)
	resident := NewResidentPool(budget)
	m := &Manager{
		cacheBase:    cacheBase,
		ramBudget:    budget,
		residentPool: resident,
		ramCache:     ramCache,
		sf:           NewSingleFlight(),
		tempTokens:   make(map[string]opToken),
		persistQueue: make(chan *persistTask, 1024),
		stopPersist:  make(chan struct{}),
		persistDone:  make(chan struct{}),
		generation:   1,
	}
	m.initMissingCacheShards()
	m.initDiskMetaShards()
	m.initKnownDirShards()
	m.initTokenShards()
	m.ramEnabled.Store(true)
	m.autoRepair.Store(true)
	var wg sync.WaitGroup
	for i := 0; i < defaultPersistWorkers; i++ {
		wg.Add(1)
		go m.persistWorker(&wg)
	}
	go func() {
		wg.Wait()
		close(m.persistDone)
	}()
	if clean, _ := config.IsDirClean(cacheBase); clean {
		_ = os.MkdirAll(cacheBase, 0755)
		_ = EnsureRootMarker(cacheBase)
	}
	m.startAsyncMetaIndexLoad()
	return m
}

func (m *Manager) Close() {
	m.stopOnce.Do(func() {
		close(m.stopPersist)
		select {
		case <-m.persistDone:
		case <-time.After(3 * time.Second):
		}
		backfillDone := make(chan struct{})
		go func() {
			m.metaBackfillWg.Wait()
			close(backfillDone)
		}()
		select {
		case <-backfillDone:
		case <-time.After(1 * time.Second):
		}
		m.waitMetaIndexLoad(500 * time.Millisecond)
		m.flushMetaIndexOnClose()
	})
}

func (m *Manager) executePersistTask(task *persistTask) {
	if task == nil {
		return
	}
	if task.extOnly {
		m.persistExtOnlyWithToken(task.ns, task.cleanKey, task.filePath, task.extMeta, task.generation, task.token)
		return
	}
	m.saveToDiskWithNSAndToken(task.ns, task.cleanKey, task.filePath, task.headers, task.data, task.generation, task.token)
}

func (m *Manager) persistExtOnlyWithToken(ns, cleanKey, filePath string, meta diskMeta, expectedGen uint64, tok opToken) bool {
	m.persistMu.RLock()
	defer m.persistMu.RUnlock()

	if expectedGen != m.generation {
		return false
	}

	normNS := sanitizeNamespace(ns)
	isSharedHostsPath := normNS != "gbf" || strings.HasPrefix(cleanKey, "hosts/")

	shard := m.tokenShardByCanon(tok.canonKey)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	if !isTokenValidLocked(shard, tok, m.generation) {
		return false
	}
	fi, err := os.Stat(filePath)
	if err != nil || fi.IsDir() || fi.Size() != meta.Size || fi.ModTime().UnixNano() != meta.MTimeNano {
		return false
	}
	if isSharedHostsPath && !checkDiskFileOwnership(normNS, cleanKey, filePath) {
		return false
	}
	return writeDiskExtFile(filePath, meta) == nil
}

func (m *Manager) persistWorker(wg *sync.WaitGroup) {
	defer wg.Done()
	for {
		select {
		case <-m.stopPersist:
			for {
				select {
				case task := <-m.persistQueue:
					m.executePersistTask(task)
				default:
					return
				}
			}
		case task := <-m.persistQueue:
			m.executePersistTask(task)
		}
	}
}

func (m *Manager) SetCacheBase(base string) {
	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	m.generation++
	m.mu.Lock()
	m.cacheBase = base
	m.mu.Unlock()

	m.ramCache.Clear()
	m.DisableBoost()
	m.resetVolatileState("缓存目录已变更")
	if clean, _ := config.IsDirClean(base); clean {
		_ = os.MkdirAll(base, 0755)
		_ = EnsureRootMarker(base)
	}
	m.startAsyncMetaIndexLoadWithBase(base, m.generation)
}

func (m *Manager) resetVolatileState(reason string) {
	m.clearMissing()
	m.clearDiskMeta()
	m.clearKnownDirs()
	m.clearTokenShards()
	m.clearTempTokens()
	m.invalidateSnapshots(reason)
	m.metaIndexLoaded.Store(false)
	m.metaIndexComplete.Store(false)
	m.metaIndexDirty.Store(false)
	m.metaBackfillStarted.Store(false)
	m.metaWritesSinceFlush.Store(0)
	m.metaLastFlushUnixNano.Store(0)
}

func (m *Manager) isMetaIndexComplete() bool {
	return m.metaIndexComplete.Load()
}

func (m *Manager) SetRAMEnabled(enabled bool) {
	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	m.ramEnabled.Store(enabled)
	if !enabled {
		m.ramCache.Clear()
	}
}

func (m *Manager) SetAutoRepair(enabled bool) {
	m.autoRepair.Store(enabled)
}

func (m *Manager) GetCacheBase() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cacheBase
}

func (m *Manager) SetRAMLimit(maxMB int) {
	newTotal := int64(maxMB) * 1024 * 1024
	if m.ramBudget != nil {
		if m.residentPool != nil && m.residentPool.Enabled() && newTotal < m.ramBudget.ResidentBytes() {
			// Lowering RAM limit below currently resident payload:
			// Safely disable Boost so that resident payload does not exceed the new configured limit
			m.DisableBoost()
		}
		m.ramBudget.SetTotalBudget(newTotal, m.ramCache)
	} else {
		m.ramCache.SetMaxBytes(newTotal)
	}
}

func (m *Manager) ResidentPool() *ResidentPool {
	return m.residentPool
}

func (m *Manager) RAMBudget() *RAMBudget {
	return m.ramBudget
}

func (m *Manager) SingleFlight() *SingleFlight {
	return m.sf
}

// PersistDrops returns the cumulative count of async disk persistence tasks
// dropped because persistQueue was full.
func (m *Manager) PersistDrops() int64 {
	if m == nil {
		return 0
	}
	return m.persistDrops.Load()
}

func sanitizeNamespace(ns string) string {
	clean := strings.ToLower(strings.TrimSpace(ns))
	clean = strings.ReplaceAll(clean, ":", "_")
	clean = strings.ReplaceAll(clean, "/", "_")
	clean = strings.ReplaceAll(clean, "\\", "_")
	clean = strings.ReplaceAll(clean, "..", "")
	if clean == "" {
		return "gbf"
	}
	return clean
}

func makeRAMKey(ns, cleanKey string) string {
	if ns == "" || ns == "gbf" {
		return cleanKey
	}
	normNS := ns
	if strings.IndexAny(ns, " \t\r\n:/\\.") >= 0 || strings.ToLower(ns) != ns {
		normNS = sanitizeNamespace(ns)
	}
	if normNS == "gbf" {
		return cleanKey
	}
	return normNS + "\x00" + cleanKey
}

func resolveDiskFileOwner(base, path string) (ns string, cleanKey string, ramKey string, ok bool) {
	rel, err := filepath.Rel(base, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", "", "", false
	}
	slashRel := filepath.ToSlash(rel)
	ns = "gbf"
	cleanKey = slashRel
	if strings.HasPrefix(slashRel, "hosts/") {
		parts := strings.SplitN(slashRel, "/", 3)
		if len(parts) == 3 && parts[1] != "" && parts[2] != "" {
			ns = sanitizeNamespace(parts[1])
			cleanKey = parts[2]
		}
		if metaBytes, err := os.ReadFile(path + ".ext"); err == nil {
			if meta, ok := parseExtFile(metaBytes); ok && meta.Namespace != "" {
				extNS := sanitizeNamespace(meta.Namespace)
				if extNS == "gbf" {
					ns = "gbf"
					cleanKey = slashRel
				} else {
					ns = extNS
				}
			}
		}
	}
	normNS, normKey, ok := canonicalizeNSAndKey(ns, cleanKey)
	if !ok {
		return "", "", "", false
	}
	return normNS, normKey, makeRAMKey(normNS, normKey), true
}

func (m *Manager) resolvePath(urlPath string) (string, bool) {
	return m.resolvePathWithNamespace("gbf", urlPath)
}

func (m *Manager) resolvePathWithNamespace(ns, urlPath string) (string, bool) {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return "", false
	}
	clean := filepath.Clean(filepath.FromSlash(cleanKey))
	if clean == "" || clean == "." {
		return "", false
	}

	// Security: Prevent path traversal, Windows drive letters, and UNC paths
	if strings.HasPrefix(clean, "..") || strings.Contains(clean, ".."+string(filepath.Separator)) {
		return "", false
	}
	if filepath.IsAbs(clean) || (len(clean) >= 2 && clean[1] == ':') || strings.HasPrefix(clean, `\\`) {
		return "", false
	}

	m.mu.RLock()
	base := m.cacheBase
	m.mu.RUnlock()

	var target string
	if normNS == "" || normNS == "gbf" {
		target = filepath.Join(base, clean)
	} else {
		target = filepath.Join(base, "hosts", normNS, clean)
	}

	rel, err := filepath.Rel(base, target)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", false
	}
	return target, true
}

func (m *Manager) HasCache(urlPath string) bool {
	return m.HasCacheWithNamespace("gbf", urlPath)
}

// HasIndexedCacheWithNamespace provides an index-first cache existence check for
// background prefetching. For standard gbf paths already indexed in diskMetaShards,
// it avoids redundant os.Stat syscalls while falling back to HasCacheWithNamespace
// on index misses or shared hosts/ paths.
func (m *Manager) HasIndexedCacheWithNamespace(ns, urlPath string) bool {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return false
	}
	ramKey := makeRAMKey(normNS, cleanKey)
	if m.residentPool != nil && m.residentPool.Enabled() {
		if _, exists := m.residentPool.Get(ramKey); exists {
			return true
		}
	}
	if m.ramEnabled.Load() && m.ramCache.Contains(ramKey) {
		return true
	}
	if m.isMissing(ramKey) {
		return false
	}
	isSharedHostsPath := normNS != "gbf" || strings.HasPrefix(cleanKey, "hosts/")
	if !isSharedHostsPath {
		if meta, exists := m.getDiskMeta(ramKey); exists && meta.exists && meta.size > 0 && (meta.namespace == "" || meta.namespace == normNS) {
			return true
		}
	}
	return m.HasCacheWithNamespace(normNS, cleanKey)
}

func (m *Manager) HasCacheWithNamespace(ns, urlPath string) bool {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return false
	}
	ns = normNS
	ramKey := makeRAMKey(ns, cleanKey)
	if m.residentPool != nil && m.residentPool.Enabled() {
		if _, ok := m.residentPool.Get(ramKey); ok {
			return true
		}
	}
	if m.ramEnabled.Load() && m.ramCache.Contains(ramKey) {
		return true
	}
	if m.isMissing(ramKey) {
		return false
	}
	filePath, ok := m.resolvePathWithNamespace(ns, cleanKey)
	if !ok {
		return false
	}
	tok := m.acquireOpToken(ns, cleanKey)
	isSharedHostsPath := ns != "gbf" || strings.HasPrefix(cleanKey, "hosts/")
	if fi, err := os.Stat(filePath); err == nil && !fi.IsDir() && fi.Size() > 0 && (!isSharedHostsPath || checkDiskFileOwnership(ns, cleanKey, filePath)) {
		m.persistMu.RLock()
		shard := m.tokenShardByCanon(tok.canonKey)
		shard.mu.Lock()
		valid := isTokenValidLocked(shard, tok, m.generation)
		if valid && isSharedHostsPath {
			if curFi, sErr := os.Stat(filePath); sErr != nil || curFi.IsDir() || !os.SameFile(fi, curFi) || !checkDiskFileOwnership(ns, cleanKey, filePath) {
				valid = false
			}
		}
		if valid {
			m.recordDiskPresence(ramKey, fi.ModTime().UnixNano(), fi.Size())
		}
		shard.mu.Unlock()
		m.persistMu.RUnlock()
		if valid {
			return true
		}
	}
	// Fallback check (only in gbf namespace)
	if ns == "gbf" {
		if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
			if altPath, ok := m.resolvePathWithNamespace("gbf", altKey); ok && altPath != "" {
				if fi, err := os.Stat(altPath); err == nil && !fi.IsDir() && fi.Size() > 0 && checkDiskFileOwnership("gbf", altKey, altPath) {
					m.persistMu.RLock()
					shard := m.tokenShardByCanon(tok.canonKey)
					shard.mu.Lock()
					valid := isTokenValidLocked(shard, tok, m.generation)
					if valid {
						m.recordDiskPresence(ramKey, fi.ModTime().UnixNano(), fi.Size())
					}
					shard.mu.Unlock()
					m.persistMu.RUnlock()
					return valid
				}
			}
		}
	}
	m.persistMu.RLock()
	shard := m.tokenShardByCanon(tok.canonKey)
	shard.mu.Lock()
	if isTokenValidLocked(shard, tok, m.generation) {
		m.deleteDiskMeta(ramKey)
		m.markMissing(ramKey)
	}
	shard.mu.Unlock()
	m.persistMu.RUnlock()
	return false
}

var reHollowedFunc = regexp.MustCompile(`(?:function(?:\s+[a-zA-Z0-9_]+)?\s*\([a-zA-Z0-9_,\s]*\)\s*|\([a-zA-Z0-9_,\s]*\)\s*=>\s*)\{\s*(?:void\s+0\s*;?|;?)\s*\}`)

func (m *Manager) CheckAndQuarantineTamperedJS(filePath string) bool {
	if !strings.HasSuffix(filePath, "set-error-handler.js") {
		return false
	}
	data, err := os.ReadFile(filePath)
	if err != nil || len(data) == 0 {
		return false
	}

	rawBytes := data
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		if gr, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
			if decompressed, err := io.ReadAll(gr); err == nil {
				rawBytes = decompressed
			}
			_ = gr.Close()
		}
	}
	rawText := string(rawBytes)
	rawLower := strings.ToLower(rawText)

	hasHollowed := reHollowedFunc.MatchString(rawText)
	hasErrorSig := strings.Contains(rawLower, "error") || strings.Contains(rawLower, "onerror")
	isMissingOriginal := !strings.Contains(rawText, "window.location.reload") &&
		!strings.Contains(rawText, "alert(") &&
		!strings.Contains(rawText, "rest/error/js")

	if hasHollowed && hasErrorSig && isMissingOriginal {
		ts := time.Now().Unix()
		quarantineTarget := fmt.Sprintf("%s.quarantine.%d", filePath, ts)
		_ = os.Rename(filePath, quarantineTarget)
		extPath := filePath + ".ext"
		if fi, err := os.Stat(extPath); err == nil && !fi.IsDir() {
			_ = os.Rename(extPath, fmt.Sprintf("%s.ext.quarantine.%d", filePath, ts))
		}
		return true
	}
	return false
}

// PeekRAMWithNamespace returns an item from RAM cache without promoting it or updating LRU order.
func (m *Manager) PeekRAMWithNamespace(ns, urlPath string) *CacheItem {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil
	}
	ramKey := makeRAMKey(normNS, cleanKey)
	if m.ramEnabled.Load() {
		if item, ok := m.ramCache.Peek(ramKey); ok {
			return item
		}
	}
	return nil
}

// PeekAnyRAMWithNamespace returns an item from ResidentPool (RAM Boost) or SLRU RAM cache
// without promoting it or updating LRU order.
func (m *Manager) PeekAnyRAMWithNamespace(ns, urlPath string) *CacheItem {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil
	}
	ramKey := makeRAMKey(normNS, cleanKey)
	if m.residentPool != nil && m.residentPool.Enabled() {
		if item, ok := m.residentPool.Get(ramKey); ok {
			return item
		}
	}
	if m.ramEnabled.Load() {
		if item, ok := m.ramCache.Peek(ramKey); ok {
			return item
		}
	}
	return nil
}

// IsInRAMWithNamespace reports whether the asset is currently resident in either
// ResidentPool (RAM Boost) or the SLRU RAM cache, with zero disk I/O.
func (m *Manager) IsInRAMWithNamespace(ns, urlPath string) bool {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return false
	}
	ramKey := makeRAMKey(normNS, cleanKey)
	if m.residentPool != nil && m.residentPool.Enabled() {
		if _, exists := m.residentPool.Get(ramKey); exists {
			return true
		}
	}
	return m.ramEnabled.Load() && m.ramCache.Contains(ramKey)
}

// WarmSingleDiskItem loads a single already-cached disk asset into the RAM SLRU
// Probationary segment without touching upstream networks or promoting Protected items,
// returning the admitted CacheItem on success. Assets larger than maxBytes or
// MaxDiskDirectReadSize are skipped.
func (m *Manager) WarmSingleDiskItem(ns, urlPath string, maxBytes int64) (*CacheItem, bool) {
	if m == nil || !m.ramEnabled.Load() {
		return nil, false
	}
	if maxBytes <= 0 || maxBytes > MaxDiskDirectReadSize {
		maxBytes = MaxDiskDirectReadSize
	}
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil, false
	}
	ns = normNS
	ramKey := makeRAMKey(ns, cleanKey)
	if m.residentPool != nil && m.residentPool.Enabled() {
		if _, exists := m.residentPool.Get(ramKey); exists {
			return nil, false
		}
	}
	if m.ramCache.Contains(ramKey) || m.isMissing(ramKey) {
		return nil, false
	}
	if meta, hasMeta := m.getDiskMeta(ramKey); hasMeta && meta.size > maxBytes {
		return nil, false
	}

	filePath, ok := m.resolvePathWithNamespace(ns, cleanKey)
	if !ok {
		return nil, false
	}
	loadKey := cleanKey
	fi, err := os.Stat(filePath)
	if (err != nil || fi.IsDir() || fi.Size() == 0) && ns == "gbf" {
		if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
			if altPath, okAlt := m.resolvePathWithNamespace("gbf", altKey); okAlt && altPath != "" {
				if altFi, altErr := os.Stat(altPath); altErr == nil && !altFi.IsDir() && altFi.Size() > 0 {
					filePath = altPath
					fi = altFi
					err = nil
					loadKey = altKey
				}
			}
		}
	}
	if err != nil || fi.IsDir() || fi.Size() == 0 || fi.Size() > maxBytes {
		return nil, false
	}

	tok := m.acquireOpToken(ns, cleanKey)
	item, err := m.loadAndValidateDiskItemWithToken(ns, loadKey, filePath, tok)
	if err != nil || item == nil || len(item.Data) == 0 || item.Size > maxBytes {
		return nil, false
	}
	item.Key = ramKey

	isSharedHostsPath := ns != "gbf" || strings.HasPrefix(cleanKey, "hosts/")
	m.persistMu.RLock()
	shard := m.tokenShardByCanon(tok.canonKey)
	shard.mu.Lock()
	admitted := false
	if isTokenValidLocked(shard, tok, m.generation) {
		if !isSharedHostsPath || checkDiskFileOwnership(ns, cleanKey, filePath) {
			if m.ramEnabled.Load() && !m.ramCache.Contains(ramKey) {
				m.ramCache.SetProbation(ramKey, item)
				admitted = true
			}
		}
	}
	shard.mu.Unlock()
	m.persistMu.RUnlock()
	if !admitted {
		return nil, false
	}
	return item, true
}

// WarmSingleDiskItemToProbation loads a single already-cached disk asset into the RAM SLRU
// Probationary segment without touching upstream networks or promoting Protected items.
// Assets larger than maxBytes or MaxDiskDirectReadSize are skipped.
func (m *Manager) WarmSingleDiskItemToProbation(ns, urlPath string, maxBytes int64) bool {
	_, ok := m.WarmSingleDiskItem(ns, urlPath, maxBytes)
	return ok
}

// TouchRAMWithNamespace touches the item in RAM cache, promoting it to Protected if it was in Probation.
func (m *Manager) TouchRAMWithNamespace(ns, urlPath string) {
	if !m.ramEnabled.Load() {
		return
	}
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return
	}
	ramKey := makeRAMKey(normNS, cleanKey)
	_, _ = m.ramCache.Get(ramKey)
}

// IsRAMProtected reports whether the asset is in the Protected segment of RAM cache.
func (m *Manager) IsRAMProtected(ns, urlPath string) bool {
	if !m.ramEnabled.Load() {
		return false
	}
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return false
	}
	ramKey := makeRAMKey(normNS, cleanKey)
	return m.ramCache.IsProtected(ramKey)
}

// loadDiskMetaFast retrieves disk metadata (size, mtime, ContentType, ContentEncoding, ETag, LastModified)
// without reading the asset file body.
// loadDiskMetaWithStat checks if an item has verified metadata matching the provided mtimeNano and size.
// If verified, it returns a CacheItem with Data == nil and ok == true.
func (m *Manager) loadDiskMetaWithStat(ns, cleanKey, filePath string, mtimeNano, size int64, tok opToken) (*CacheItem, bool) {
	ramKey := makeRAMKey(ns, cleanKey)
	normNS := sanitizeNamespace(ns)
	isSharedHostsPath := normNS != "gbf" || strings.HasPrefix(cleanKey, "hosts/")

	// 1. Check in-memory metadata index
	if meta, ok := m.getDiskMeta(ramKey); ok && meta.hasMeta && meta.verified && meta.mtimeNano == mtimeNano && meta.size == size && (meta.namespace == "" || meta.namespace == normNS) {
		if isSharedHostsPath {
			m.persistMu.RLock()
			shard := m.tokenShardByCanon(tok.canonKey)
			shard.mu.Lock()
			valid := isTokenValidLocked(shard, tok, m.generation)
			if valid {
				if curFi, sErr := os.Stat(filePath); sErr != nil || curFi.IsDir() || curFi.Size() != size || curFi.ModTime().UnixNano() != mtimeNano || !checkDiskFileOwnership(normNS, cleanKey, filePath) {
					valid = false
				}
			}
			shard.mu.Unlock()
			m.persistMu.RUnlock()
			if !valid {
				return nil, false
			}
		}
		ct := resolveContentType(meta.contentType, filePath)
		etag := meta.etag
		if etag == "" {
			etag = fmt.Sprintf("\"%x-%x\"", mtimeNano/1e9, size)
		}
		ce := meta.contentEncoding
		needCE := ce == "" && !meta.ceChecked
		needText := !meta.textValidated && hasTextAssetExtension(cleanKey)
		if needCE || needText {
			var checked bool
			var probeStatus cacheStreamCheckStatus
			ce, checked, probeStatus = m.probeDiskBodyMeta(cleanKey, filePath, ce, needText)
			if probeStatus == cacheStreamCorrupted {
				m.evictCorruptedDiskMetaFile(normNS, cleanKey, filePath, mtimeNano, size, tok, isSharedHostsPath)
				return nil, false
			}
			if probeStatus == cacheStreamIOError && needText {
				return nil, false
			}
			if probeStatus == cacheStreamOK && (checked || needText) {
				m.persistMu.RLock()
				shard := m.tokenShardByCanon(tok.canonKey)
				shard.mu.Lock()
				if isTokenValidLocked(shard, tok, m.generation) {
					if !isSharedHostsPath || checkDiskFileOwnership(normNS, cleanKey, filePath) {
						m.markDiskMetaProbed(ramKey, mtimeNano, size, ce, checked, needText)
					}
				}
				shard.mu.Unlock()
				m.persistMu.RUnlock()
			}
		}
		return &CacheItem{
			Key:             ramKey,
			ContentType:     ct,
			ContentEncoding: ce,
			ETag:            etag,
			LastModified:    meta.lastModified,
			Size:            size,
			Data:            nil,
		}, true
	}

	// 2. Check .ext on disk
	extPath := filePath + ".ext"
	var metaBytes []byte
	var err error
	if isSharedHostsPath {
		m.persistMu.RLock()
		shard := m.tokenShardByCanon(tok.canonKey)
		shard.mu.Lock()
		if curFi, sErr := os.Stat(filePath); sErr != nil || curFi.IsDir() || curFi.Size() != size || curFi.ModTime().UnixNano() != mtimeNano {
			err = os.ErrNotExist
		} else {
			metaBytes, err = os.ReadFile(extPath)
		}
		shard.mu.Unlock()
		m.persistMu.RUnlock()
	} else {
		metaBytes, err = os.ReadFile(extPath)
	}
	if err != nil {
		return nil, false
	}

	meta, ok := parseExtFile(metaBytes)
	if !ok || !meta.Verified || meta.Size != size || meta.MTimeNano != mtimeNano || !isDiskFileOwnedByNamespace(normNS, cleanKey, meta, true) {
		return nil, false
	}

	contentType := resolveContentType(meta.ContentType, filePath)

	etag := meta.ETag
	if etag == "" {
		etag = fmt.Sprintf("\"%x-%x\"", mtimeNano/1e9, size)
	}
	metaTextValidated := meta.ValidationLevel >= CurrentTextValidationLevel
	needText := !metaTextValidated && hasTextAssetExtension(cleanKey)
	ce, ceChecked, probeStatus := m.probeDiskBodyMeta(cleanKey, filePath, meta.ContentEncoding, needText)
	if probeStatus == cacheStreamCorrupted {
		m.evictCorruptedDiskMetaFile(normNS, cleanKey, filePath, mtimeNano, size, tok, isSharedHostsPath)
		return nil, false
	}
	if probeStatus == cacheStreamIOError && needText {
		return nil, false
	}

	// Populate in-memory index for future fast lookups only if opToken is still valid
	m.persistMu.RLock()
	shard := m.tokenShardByCanon(tok.canonKey)
	shard.mu.Lock()
	if !isTokenValidLocked(shard, tok, m.generation) {
		shard.mu.Unlock()
		m.persistMu.RUnlock()
		return nil, false
	}
	if isSharedHostsPath {
		if curFi, sErr := os.Stat(filePath); sErr != nil || curFi.IsDir() || curFi.Size() != size || curFi.ModTime().UnixNano() != mtimeNano || !checkDiskFileOwnership(normNS, cleanKey, filePath) {
			shard.mu.Unlock()
			m.persistMu.RUnlock()
			return nil, false
		}
	}
	m.setDiskMeta(ramKey, diskMetaEntry{
		namespace:       normNS,
		mtimeNano:       mtimeNano,
		size:            size,
		contentType:     contentType,
		contentEncoding: ce,
		etag:            etag,
		lastModified:    meta.LastModified,
		exists:          true,
		hasMeta:         true,
		verified:        true,
		textValidated:   metaTextValidated || (needText && probeStatus == cacheStreamOK),
		ceChecked:       ceChecked,
	})
	shard.mu.Unlock()
	m.persistMu.RUnlock()

	return &CacheItem{
		Key:             ramKey,
		ContentType:     contentType,
		ContentEncoding: ce,
		ETag:            etag,
		LastModified:    meta.LastModified,
		Size:            size,
		Data:            nil,
	}, true
}

// loadDiskMetaFast verifies disk cache metadata without reading the body.
// It verifies that:
// 1. The physical file exists, is not a directory, and has non-zero size.
// 2. The file's size and mtime match either the in-memory verified metadata or the .ext file metadata.
// 3. The cache item has been previously verified (Verified == true).
// If verified, it returns a CacheItem with Data == nil and ok == true.
// If unverified, changed, or missing, it returns nil, false.
func (m *Manager) loadDiskMetaFast(ns, cleanKey, filePath string) (*CacheItem, bool) {
	// Exclude special JS files that require runtime AST quarantine checking
	if m.autoRepair.Load() && strings.HasSuffix(cleanKey, "set-error-handler.js") {
		return nil, false
	}

	// Read-only fast path for standard gbf assets already indexed as verified + ceChecked:
	// avoids contending on the 16-shard tokenShard mutexes while background writes are flushing.
	normNS := sanitizeNamespace(ns)
	isSharedHostsPath := normNS != "gbf" || strings.HasPrefix(cleanKey, "hosts/")
	if !isSharedHostsPath {
		fi, err := os.Stat(filePath)
		if err != nil || fi.IsDir() || fi.Size() == 0 {
			return nil, false
		}
		mtimeNano := fi.ModTime().UnixNano()
		size := fi.Size()
		ramKey := makeRAMKey(normNS, cleanKey)
		if meta, ok := m.getDiskMeta(ramKey); ok && meta.hasMeta && isDiskMetaTrustworthy(cleanKey, meta.verified, meta.textValidated) &&
			(meta.contentEncoding != "" || meta.ceChecked) &&
			meta.mtimeNano == mtimeNano && meta.size == size &&
			(meta.namespace == "" || meta.namespace == normNS) {
			ct := resolveContentType(meta.contentType, filePath)
			etag := meta.etag
			if etag == "" {
				etag = fmt.Sprintf("\"%x-%x\"", mtimeNano/1e9, size)
			}
			return &CacheItem{
				Key:             ramKey,
				ContentType:     ct,
				ContentEncoding: meta.contentEncoding,
				ETag:            etag,
				LastModified:    meta.lastModified,
				Size:            size,
				Data:            nil,
			}, true
		}
	}

	tok := m.acquireOpToken(ns, cleanKey)

	fi, err := os.Stat(filePath)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		return nil, false
	}

	return m.loadDiskMetaWithStat(ns, cleanKey, filePath, fi.ModTime().UnixNano(), fi.Size(), tok)
}

// GetMetadataWithNamespace returns a CacheItem containing metadata (ContentType, ContentEncoding,
// ETag, LastModified, Size) without reading the underlying file body into memory (Data is nil for disk hits).
// It queries RAM-BOOST, RAM Cache, and verified disk cache metadata.
// If the asset is not in RAM and has not been verified on disk, it returns nil to allow the caller
// to fall back to the standard GetWithNamespace path.
func (m *Manager) GetMetadataWithNamespace(ns, urlPath string) (*CacheItem, string) {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil, ""
	}
	ns = normNS
	ramKey := makeRAMKey(ns, cleanKey)

	// 1. Check Resident Pool if Boost is active
	if m.residentPool != nil && m.residentPool.Enabled() {
		if item, ok := m.residentPool.Get(ramKey); ok {
			return item, "RAM-BOOST"
		}
	}

	// 2. Check RAM Cache
	if m.ramEnabled.Load() {
		if item, ok := m.ramCache.Get(ramKey); ok {
			return item, "RAM"
		}
	}

	// Negative cache check
	if m.isMissing(ramKey) {
		return nil, ""
	}

	// 3. Check Disk Cache metadata fastpath
	filePath, ok := m.resolvePathWithNamespace(ns, cleanKey)
	if !ok {
		return nil, ""
	}

	if item, ok := m.loadDiskMetaFast(ns, cleanKey, filePath); ok {
		return item, "DISK"
	}

	// Check fallback path for "gbf" namespace
	if ns == "gbf" {
		if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
			if altPath, ok := m.resolvePathWithNamespace("gbf", altKey); ok {
				if item, ok := m.loadDiskMetaFast("gbf", altKey, altPath); ok {
					item.Key = ramKey
					return item, "DISK"
				}
			}
		}
	}

	return nil, ""
}

// VerifyAndGetMetadataWithNamespace validates an unverified disk cache file in-place (reading only
// the 512B header for uncompressed files or streaming Gzip) without loading the entire file into RAM,
// promotes its metadata to Verified=true, and returns a metadata-only CacheItem (Data == nil).
func (m *Manager) VerifyAndGetMetadataWithNamespace(ns, urlPath string) (*CacheItem, string) {
	if item, src := m.GetMetadataWithNamespace(ns, urlPath); item != nil {
		return item, src
	}

	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil, ""
	}
	ns = normNS
	ramKey := makeRAMKey(ns, cleanKey)

	if m.isMissing(ramKey) {
		return nil, ""
	}

	filePath, ok := m.resolvePathWithNamespace(ns, cleanKey)
	if !ok {
		return nil, ""
	}

	tok := m.acquireOpToken(ns, cleanKey)
	item, err := m.verifyDiskMetaOnlyWithToken(ns, cleanKey, filePath, tok)
	if err != nil {
		if ns == "gbf" {
			if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
				if altPath, ok := m.resolvePathWithNamespace("gbf", altKey); ok && altPath != "" {
					if item2, err2 := m.verifyDiskMetaOnlyWithToken("gbf", altKey, altPath, tok); err2 == nil && item2 != nil {
						item2.Key = ramKey
						m.persistMu.RLock()
						shard := m.tokenShardByCanon(tok.canonKey)
						shard.mu.Lock()
						if isTokenValidLocked(shard, tok, m.generation) {
							if altMeta, hasAlt := m.getDiskMeta(makeRAMKey("gbf", altKey)); hasAlt {
								m.setDiskMeta(ramKey, diskMetaEntry{
									namespace:       "gbf",
									mtimeNano:       altMeta.mtimeNano,
									size:            altMeta.size,
									contentType:     item2.ContentType,
									contentEncoding: item2.ContentEncoding,
									etag:            item2.ETag,
									lastModified:    item2.LastModified,
									exists:          true,
									hasMeta:         true,
									verified:        altMeta.verified,
									textValidated:   altMeta.textValidated,
									ceChecked:       altMeta.ceChecked,
								})
							}
						}
						shard.mu.Unlock()
						m.persistMu.RUnlock()
						return item2, "DISK"
					}
				}
			}
		}
		m.persistMu.RLock()
		shard := m.tokenShardByCanon(tok.canonKey)
		shard.mu.Lock()
		if isTokenValidLocked(shard, tok, m.generation) {
			m.markMissing(ramKey)
		}
		shard.mu.Unlock()
		m.persistMu.RUnlock()
		return nil, ""
	}
	return item, "DISK"
}

func (m *Manager) verifyDiskMetaOnlyWithToken(ns, cleanKey, filePath string, tok opToken) (*CacheItem, error) {
	ramKey := makeRAMKey(ns, cleanKey)
	normNS := sanitizeNamespace(ns)
	isSharedHostsPath := normNS != "gbf" || strings.HasPrefix(cleanKey, "hosts/")

	if m.autoRepair.Load() && strings.HasSuffix(cleanKey, "set-error-handler.js") {
		if m.CheckAndQuarantineTamperedJS(filePath) {
			m.deleteDiskMeta(ramKey)
			if m.residentPool != nil {
				m.residentPool.Delete(ramKey)
			}
			return nil, fmt.Errorf("tampered JS quarantined: %s", filePath)
		}
	}

	extPath := filePath + ".ext"
	contentType := ""
	contentEncoding := ""
	etag := ""
	lastMod := ""
	var parsedMeta diskMeta
	var hasExt bool
	var fi os.FileInfo
	var mtimeNano, size int64
	var head [32]byte
	var nHead int

	if isSharedHostsPath {
		m.persistMu.RLock()
		shard := m.tokenShardByCanon(tok.canonKey)
		shard.mu.Lock()
		f, err := os.Open(filePath)
		if err != nil {
			shard.mu.Unlock()
			m.persistMu.RUnlock()
			m.deleteDiskMeta(ramKey)
			return nil, err
		}
		fi, err = f.Stat()
		if err != nil || fi.IsDir() || fi.Size() == 0 {
			_ = f.Close()
			shard.mu.Unlock()
			m.persistMu.RUnlock()
			m.deleteDiskMeta(ramKey)
			return nil, fmt.Errorf("invalid cache file: %s", filePath)
		}
		mtimeNano = fi.ModTime().UnixNano()
		size = fi.Size()
		nHead, _ = io.ReadFull(f, head[:])
		_ = f.Close()
		metaBytes, rErr := os.ReadFile(extPath)
		shard.mu.Unlock()
		m.persistMu.RUnlock()
		if rErr == nil {
			if meta, ok := parseExtFile(metaBytes); ok {
				parsedMeta = meta
				hasExt = true
				contentType = meta.ContentType
				contentEncoding = meta.ContentEncoding
				etag = meta.ETag
				lastMod = meta.LastModified
			}
		}
	} else {
		f, err := os.Open(filePath)
		if err != nil {
			m.deleteDiskMeta(ramKey)
			return nil, err
		}
		fi, err = f.Stat()
		if err != nil || fi.IsDir() || fi.Size() == 0 {
			_ = f.Close()
			m.deleteDiskMeta(ramKey)
			return nil, fmt.Errorf("invalid cache file: %s", filePath)
		}
		mtimeNano = fi.ModTime().UnixNano()
		size = fi.Size()
		nHead, _ = io.ReadFull(f, head[:])
		_ = f.Close()
		if metaBytes, err := os.ReadFile(extPath); err == nil {
			if meta, ok := parseExtFile(metaBytes); ok {
				parsedMeta = meta
				hasExt = true
				contentType = meta.ContentType
				contentEncoding = meta.ContentEncoding
				etag = meta.ETag
				lastMod = meta.LastModified
			}
		}
	}
	if !isDiskFileOwnedByNamespace(normNS, cleanKey, parsedMeta, hasExt) {
		m.deleteDiskMeta(ramKey)
		return nil, fmt.Errorf("namespace mismatch for cache file: %s", filePath)
	}
	contentType = resolveContentType(contentType, filePath)

	if !IsValidCacheFileWithEncoding(cleanKey, contentType, contentEncoding, filePath) {
		m.deleteDiskMeta(ramKey)
		if m.autoRepair.Load() {
			_ = os.Remove(filePath)
			_ = os.Remove(extPath)
			if m.residentPool != nil {
				m.residentPool.Delete(ramKey)
			}
		}
		return nil, fmt.Errorf("invalid cache content: %s", filePath)
	}

	if etag == "" {
		etag = fmt.Sprintf("\"%x-%x\"", mtimeNano/1e9, size)
	}
	if nHead == 0 {
		m.deleteDiskMeta(ramKey)
		return nil, fmt.Errorf("failed to read cache header: %s", filePath)
	}
	normalizedCE, ceOK := NormalizeContentEncoding(head[:nHead], contentEncoding)
	if !ceOK {
		m.deleteDiskMeta(ramKey)
		if m.autoRepair.Load() {
			_ = os.Remove(filePath)
			_ = os.Remove(extPath)
			if m.residentPool != nil {
				m.residentPool.Delete(ramKey)
			}
		}
		return nil, fmt.Errorf("cache entry encoding conflict: %s", filePath)
	}
	contentEncoding = normalizedCE

	var extTask *persistTask
	m.persistMu.RLock()
	shard := m.tokenShardByCanon(tok.canonKey)
	shard.mu.Lock()
	if isTokenValidLocked(shard, tok, m.generation) {
		stillSame := true
		if isSharedHostsPath {
			if curFi, sErr := os.Stat(filePath); sErr != nil || curFi.IsDir() || !os.SameFile(fi, curFi) || curFi.Size() != size || curFi.ModTime().UnixNano() != mtimeNano || !checkDiskFileOwnership(normNS, cleanKey, filePath) {
				stillSame = false
			}
		}
		if !stillSame {
			shard.mu.Unlock()
			m.persistMu.RUnlock()
			m.deleteDiskMeta(ramKey)
			return nil, fmt.Errorf("cache file ownership changed during verification: %s", filePath)
		}
		m.setDiskMeta(ramKey, diskMetaEntry{
			namespace:       normNS,
			mtimeNano:       mtimeNano,
			size:            size,
			contentType:     contentType,
			contentEncoding: contentEncoding,
			etag:            etag,
			lastModified:    lastMod,
			exists:          true,
			hasMeta:         true,
			verified:        true,
			textValidated:   true,
			ceChecked:       true,
		})
		extTask = &persistTask{
			ns:         normNS,
			cleanKey:   cleanKey,
			filePath:   filePath,
			extOnly:    true,
			generation: m.generation,
			token:      tok,
			extMeta: diskMeta{
				Namespace:       normNS,
				LastModified:    lastMod,
				ETag:            etag,
				AccessTime:      time.Now().Unix(),
				ContentEncoding: contentEncoding,
				ContentType:     contentType,
				Version:         1,
				Verified:        true,
				ValidationLevel: CurrentTextValidationLevel,
				Size:            size,
				MTimeNano:       mtimeNano,
			},
		}
	}
	shard.mu.Unlock()
	m.persistMu.RUnlock()

	if extTask != nil {
		if m.persistQueue != nil {
			select {
			case <-m.stopPersist:
			default:
				select {
				case m.persistQueue <- extTask:
				default:
					m.persistDrops.Add(1)
				}
			}
		} else {
			_ = writeDiskExtFile(filePath, extTask.extMeta)
		}
	}

	return &CacheItem{
		Key:             ramKey,
		Data:            nil,
		ContentType:     contentType,
		ContentEncoding: contentEncoding,
		ETag:            etag,
		LastModified:    lastMod,
		Size:            size,
	}, nil
}

func (m *Manager) Get(urlPath string) (*CacheItem, string) {
	return m.GetWithNamespace("gbf", urlPath)
}

func (m *Manager) GetWithNamespace(ns, urlPath string) (*CacheItem, string) {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil, ""
	}
	ns = normNS
	ramKey := makeRAMKey(ns, cleanKey)

	// 1. Check Resident Pool if Boost is active
	if m.residentPool != nil && m.residentPool.Enabled() {
		if item, ok := m.residentPool.Get(ramKey); ok {
			return item, "RAM-BOOST"
		}
	}

	// 2. Check RAM Cache
	if m.ramEnabled.Load() {
		if item, ok := m.ramCache.Get(ramKey); ok {
			return item, "RAM"
		}
	}

	// Negative cache check
	if m.isMissing(ramKey) {
		return nil, ""
	}

	// 2. Check Disk Cache
	filePath, ok := m.resolvePathWithNamespace(ns, cleanKey)
	if !ok {
		return nil, ""
	}

	tok := m.acquireOpToken(ns, cleanKey)
	usedAltKey := ""
	item, err := m.loadAndValidateDiskItemWithToken(ns, cleanKey, filePath, tok)
	if err != nil {
		if ns == "gbf" {
			// Try fallback: prepend or strip "assets" for gbf namespace
			if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
				if altPath, ok := m.resolvePathWithNamespace("gbf", altKey); ok && altPath != "" {
					if item2, err2 := m.loadAndValidateDiskItemWithToken("gbf", altKey, altPath, tok); err2 == nil && item2 != nil {
						item2.Key = ramKey
						item = item2
						usedAltKey = altKey
					} else {
						m.markMissingIfTokenValid(ramKey, tok)
						return nil, ""
					}
				} else {
					m.markMissingIfTokenValid(ramKey, tok)
					return nil, ""
				}
			} else {
				m.markMissingIfTokenValid(ramKey, tok)
				return nil, ""
			}
		} else {
			m.markMissingIfTokenValid(ramKey, tok)
			return nil, ""
		}
	}

	// Store into RAM cache and alias diskMeta only when opToken is still valid.
	// If the entry was invalidated while disk read was in flight, the in-flight request
	// completes using the loaded bytes, but MUST NOT backfill stale state into RAM or diskMeta.
	if item != nil {
		isSharedHostsPath := ns != "gbf" || strings.HasPrefix(cleanKey, "hosts/")
		m.persistMu.RLock()
		shard := m.tokenShardByCanon(tok.canonKey)
		shard.mu.Lock()
		if isTokenValidLocked(shard, tok, m.generation) {
			canBackfill := true
			if isSharedHostsPath && !checkDiskFileOwnership(ns, cleanKey, filePath) {
				canBackfill = false
			}
			if canBackfill {
				if usedAltKey != "" {
					if altMeta, hasAlt := m.getDiskMeta(makeRAMKey("gbf", usedAltKey)); hasAlt {
						m.setDiskMeta(ramKey, diskMetaEntry{
							namespace:       "gbf",
							mtimeNano:       altMeta.mtimeNano,
							size:            altMeta.size,
							contentType:     item.ContentType,
							contentEncoding: item.ContentEncoding,
							etag:            item.ETag,
							lastModified:    item.LastModified,
							exists:          true,
							hasMeta:         true,
							verified:        altMeta.verified,
							textValidated:   altMeta.textValidated,
							ceChecked:       true,
						})
					}
				}
				if m.ramEnabled.Load() && len(item.Data) > 0 && item.Size <= MaxDiskDirectReadSize {
					m.ramCache.SetProbation(ramKey, item)
				}
			}
		}
		shard.mu.Unlock()
		m.persistMu.RUnlock()
	}
	return item, "DISK"
}

func (m *Manager) markMissingIfTokenValid(ramKey string, tok opToken) {
	m.persistMu.RLock()
	shard := m.tokenShardByCanon(tok.canonKey)
	shard.mu.Lock()
	if isTokenValidLocked(shard, tok, m.generation) {
		m.markMissing(ramKey)
	}
	shard.mu.Unlock()
	m.persistMu.RUnlock()
}

func (m *Manager) loadAndValidateDiskItem(ns string, cleanKey string, filePath string) (*CacheItem, error) {
	tok := m.acquireOpToken(ns, cleanKey)
	return m.loadAndValidateDiskItemWithToken(ns, cleanKey, filePath, tok)
}

func (m *Manager) loadAndValidateDiskItemWithToken(ns string, cleanKey string, filePath string, tok opToken) (*CacheItem, error) {
	ramKey := makeRAMKey(ns, cleanKey)
	normNS := sanitizeNamespace(ns)
	isSharedHostsPath := normNS != "gbf" || strings.HasPrefix(cleanKey, "hosts/")

	if m.autoRepair.Load() && strings.HasSuffix(cleanKey, "set-error-handler.js") {
		if m.CheckAndQuarantineTamperedJS(filePath) {
			m.deleteDiskMeta(ramKey)
			if m.residentPool != nil {
				m.residentPool.Delete(ramKey)
			}
			return nil, fmt.Errorf("tampered JS quarantined: %s", filePath)
		}
	}

	extPath := filePath + ".ext"
	contentType := ""
	contentEncoding := ""
	etag := ""
	lastMod := ""
	needsIndexSave := false
	extVerified := false
	var fi os.FileInfo
	var mtimeNano, size int64
	var data []byte

	if isSharedHostsPath {
		m.persistMu.RLock()
		shard := m.tokenShardByCanon(tok.canonKey)
		shard.mu.Lock()
		f, err := os.Open(filePath)
		if err != nil {
			shard.mu.Unlock()
			m.persistMu.RUnlock()
			m.deleteDiskMeta(ramKey)
			return nil, err
		}
		fi, err = f.Stat()
		if err != nil || fi.IsDir() || fi.Size() == 0 {
			_ = f.Close()
			shard.mu.Unlock()
			m.persistMu.RUnlock()
			m.deleteDiskMeta(ramKey)
			if fi != nil && fi.Size() == 0 {
				return nil, fmt.Errorf("empty cache file: %s", filePath)
			}
			return nil, fmt.Errorf("invalid cache file: %s", filePath)
		}
		mtimeNano = fi.ModTime().UnixNano()
		size = fi.Size()
		data, err = readDiskFile(f, size)
		if err == nil && int64(len(data)) != size {
			size = int64(len(data))
			if fi2, err2 := f.Stat(); err2 == nil {
				mtimeNano = fi2.ModTime().UnixNano()
			}
		}
		_ = f.Close()
		if err != nil || len(data) == 0 {
			shard.mu.Unlock()
			m.persistMu.RUnlock()
			m.deleteDiskMeta(ramKey)
			return nil, fmt.Errorf("failed to read cache file: %s", filePath)
		}
		metaBytes, rErr := os.ReadFile(extPath)
		shard.mu.Unlock()
		m.persistMu.RUnlock()

		var parsedMeta diskMeta
		var hasExt bool
		if rErr == nil {
			if meta, ok := parseExtFile(metaBytes); ok {
				parsedMeta = meta
				hasExt = true
				contentType = meta.ContentType
				contentEncoding = meta.ContentEncoding
				etag = meta.ETag
				lastMod = meta.LastModified
				if isDiskMetaTrustworthy(cleanKey, meta.Verified, meta.ValidationLevel >= CurrentTextValidationLevel) && meta.Size == size && meta.MTimeNano == mtimeNano {
					extVerified = true
				}
			}
		}
		if !isDiskFileOwnedByNamespace(normNS, cleanKey, parsedMeta, hasExt) {
			m.deleteDiskMeta(ramKey)
			return nil, fmt.Errorf("namespace mismatch for cache file: %s", filePath)
		}
		if meta, ok := m.getDiskMeta(ramKey); !ok || !meta.hasMeta || meta.mtimeNano != mtimeNano || meta.size != size || meta.namespace != normNS {
			needsIndexSave = true
		}
	} else {
		f, err := os.Open(filePath)
		if err != nil {
			m.deleteDiskMeta(ramKey)
			return nil, err
		}

		fi, err = f.Stat()
		if err != nil || fi.IsDir() || fi.Size() == 0 {
			_ = f.Close()
			m.deleteDiskMeta(ramKey)
			if fi != nil && fi.Size() == 0 {
				return nil, fmt.Errorf("empty cache file: %s", filePath)
			}
			return nil, fmt.Errorf("invalid cache file: %s", filePath)
		}

		mtimeNano = fi.ModTime().UnixNano()
		size = fi.Size()

		data, err = readDiskFile(f, size)
		if err == nil && int64(len(data)) != size {
			size = int64(len(data))
			if fi2, err2 := f.Stat(); err2 == nil {
				mtimeNano = fi2.ModTime().UnixNano()
			}
		}
		_ = f.Close()
		if err != nil || len(data) == 0 {
			m.deleteDiskMeta(ramKey)
			return nil, fmt.Errorf("failed to read cache file: %s", filePath)
		}

		if meta, ok := m.getDiskMeta(ramKey); ok && meta.hasMeta && meta.mtimeNano == mtimeNano && meta.size == size && (meta.namespace == "" || meta.namespace == normNS) {
			contentType = meta.contentType
			contentEncoding = meta.contentEncoding
			etag = meta.etag
			lastMod = meta.lastModified
			extVerified = isDiskMetaTrustworthy(cleanKey, meta.verified, meta.textValidated)
		} else {
			needsIndexSave = true
			var parsedMeta diskMeta
			var hasExt bool
			if metaBytes, err := os.ReadFile(extPath); err == nil {
				if meta, ok := parseExtFile(metaBytes); ok {
					parsedMeta = meta
					hasExt = true
					contentType = meta.ContentType
					contentEncoding = meta.ContentEncoding
					etag = meta.ETag
					lastMod = meta.LastModified
					if isDiskMetaTrustworthy(cleanKey, meta.Verified, meta.ValidationLevel >= CurrentTextValidationLevel) && meta.Size == size && meta.MTimeNano == mtimeNano {
						extVerified = true
					}
				}
			}
			if !isDiskFileOwnedByNamespace(normNS, cleanKey, parsedMeta, hasExt) {
				m.deleteDiskMeta(ramKey)
				return nil, fmt.Errorf("namespace mismatch for cache file: %s", filePath)
			}
		}
	}

	contentType = resolveContentType(contentType, filePath)

	validContent := false
	if extVerified {
		// This file previously passed full cache validation (IsValidCacheContent)
		// and its physical size + mtimeNano still match the verified metadata.
		validContent = !strings.Contains(strings.ToLower(contentType), "text/html")
	} else {
		validContent = IsValidCacheContentWithEncoding(cleanKey, contentType, contentEncoding, data)
	}
	if !validContent {
		m.deleteDiskMeta(ramKey)
		if m.autoRepair.Load() {
			_ = os.Remove(filePath)
			_ = os.Remove(extPath)
			if m.residentPool != nil {
				m.residentPool.Delete(ramKey)
			}
		}
		return nil, fmt.Errorf("invalid cache content: %s", filePath)
	}

	if etag == "" {
		etag = fmt.Sprintf("\"%x-%x\"", mtimeNano/1e9, size)
	}

	// Align the persisted encoding tag with the actual body. An entry whose bytes
	// contradict its tag is treated as corrupt and evicted so a bad write can never
	// keep serving an undecodable asset.
	normalizedCE, ceOK := NormalizeContentEncoding(data, contentEncoding)
	if !ceOK {
		m.deleteDiskMeta(ramKey)
		return nil, fmt.Errorf("cache entry encoding conflict: %s", filePath)
	}
	contentEncoding = normalizedCE

	if needsIndexSave || !extVerified {
		m.persistMu.RLock()
		shard := m.tokenShardByCanon(tok.canonKey)
		shard.mu.Lock()
		if isTokenValidLocked(shard, tok, m.generation) {
			stillSame := true
			if isSharedHostsPath {
				if curFi, sErr := os.Stat(filePath); sErr != nil || curFi.IsDir() || !os.SameFile(fi, curFi) || curFi.Size() != size || curFi.ModTime().UnixNano() != mtimeNano || !checkDiskFileOwnership(normNS, cleanKey, filePath) {
					stillSame = false
				}
			}
			if !stillSame {
				shard.mu.Unlock()
				m.persistMu.RUnlock()
				m.deleteDiskMeta(ramKey)
				return nil, fmt.Errorf("cache file ownership changed during load: %s", filePath)
			}
			m.setDiskMeta(ramKey, diskMetaEntry{
				namespace:       normNS,
				mtimeNano:       mtimeNano,
				size:            size,
				contentType:     contentType,
				contentEncoding: contentEncoding,
				etag:            etag,
				lastModified:    lastMod,
				exists:          true,
				hasMeta:         true,
				verified:        true,
				textValidated:   true,
				ceChecked:       true,
			})
			if !extVerified {
				_ = writeDiskExtFile(filePath, diskMeta{
					Namespace:       normNS,
					LastModified:    lastMod,
					ETag:            etag,
					AccessTime:      time.Now().Unix(),
					ContentEncoding: contentEncoding,
					ContentType:     contentType,
					Version:         1,
					Verified:        true,
					ValidationLevel: CurrentTextValidationLevel,
					Size:            size,
					MTimeNano:       mtimeNano,
				})
			}
		}
		shard.mu.Unlock()
		m.persistMu.RUnlock()
	}

	return &CacheItem{
		Key:             ramKey,
		Data:            data,
		ContentType:     contentType,
		ContentEncoding: contentEncoding,
		ETag:            etag,
		LastModified:    lastMod,
		Size:            size,
	}, nil
}

// readDiskFile reads the complete contents of f using a buffer preallocated
// according to known file size, preserving byte-for-byte integrity and handling
// edge cases such as files shrinking or growing between Stat and Read.
func readDiskFile(f *os.File, size int64) ([]byte, error) {
	if size <= 0 || size > 1<<30 {
		return io.ReadAll(f)
	}

	data := make([]byte, 0, size+1)
	for {
		if len(data) >= cap(data) {
			d := append(data[:cap(data)], 0)
			data = d[:len(data)]
		}
		n, err := f.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return data, err
		}
	}
}

var fallbackTimestampRe = regexp.MustCompile(`^(assets(?:_(?:en|jp))?)/(\d+)/(.+)$`)

func (m *Manager) GetFallback(urlPath string) (*CacheItem, string) {
	// First check direct
	if item, src := m.Get(urlPath); item != nil {
		return item, src
	}

	clean := strings.TrimPrefix(strings.Split(urlPath, "?")[0], "/")

	// Versioned asset fallback: /(assets(?:_(?:en|jp))?)/(\d+)/(.+)
	if mVer := fallbackTimestampRe.FindStringSubmatch(clean); len(mVer) == 4 {
		prefix, reqVer, subpath := mVer[1], mVer[2], mVer[3]
		m.mu.RLock()
		base := m.cacheBase
		m.mu.RUnlock()

		prefixDir := filepath.Join(base, prefix)
		entries, err := os.ReadDir(prefixDir)
		if err == nil {
			var versions []string
			for _, e := range entries {
				if e.IsDir() && e.Name() != reqVer {
					if _, err := strconv.Atoi(e.Name()); err == nil {
						versions = append(versions, e.Name())
					}
				}
			}
			sort.Slice(versions, func(i, j int) bool {
				v1, _ := strconv.Atoi(versions[i])
				v2, _ := strconv.Atoi(versions[j])
				return v1 > v2
			})
			if len(versions) > DefaultVersionKeep {
				// Match the default retention window so fallback never scans
				// versions that cleanup would have removed.
				versions = versions[:DefaultVersionKeep]
			}

			for _, v := range versions {
				candUrl := fmt.Sprintf("/%s/%s/%s", prefix, v, subpath)
				if item, _ := m.Get(candUrl); item != nil {
					return item, fmt.Sprintf("STALE-VERSION-%s", v)
				}
			}
		}
	}

	// Cross-lang fallback: /assets_en/ <-> /assets/
	if strings.HasPrefix(clean, "assets_en/") {
		alt := "assets/" + strings.TrimPrefix(clean, "assets_en/")
		if item, _ := m.Get(alt); item != nil {
			return item, "CROSS-LANG-JP"
		}
	} else if strings.HasPrefix(clean, "assets/") {
		alt := "assets_en/" + strings.TrimPrefix(clean, "assets/")
		if item, _ := m.Get(alt); item != nil {
			return item, "CROSS-LANG-EN"
		}
	}

	return nil, ""
}

func getHeader(h map[string]string, key string) string {
	kLower := strings.ToLower(key)
	if v, ok := h[kLower]; ok {
		return v
	}
	for k, v := range h {
		if strings.EqualFold(k, kLower) {
			return v
		}
	}
	return ""
}

// NormalizeContentEncoding aligns the declared Content-Encoding with the actual
// body encoding so a cache entry can never pair compressed bytes with an empty or
// mismatched tag. It inspects only the first 4 bytes (magic number) and never
// decompresses, recompresses, or mutates the payload.
//
// The second return value is false when the body magic number contradicts a
// non-empty declaration (for example a gzip stream declared as "br"). Callers must
// refuse to cache such a response instead of persisting an undecodable entry.
//
// Recognized encodings are gzip (1f 8b) and zstd (28 b5 2f fd). Brotli has no
// stable magic number and is therefore passed through unchanged; plaintext
// declared as gzip keeps the historical "already decompressed" behavior.
func NormalizeContentEncoding(data []byte, ce string) (string, bool) {
	isGzip := len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b
	isZstd := len(data) >= 4 && data[0] == 0x28 && data[1] == 0xb5 && data[2] == 0x2f && data[3] == 0xfd

	// Fast path: the common case (lowercase tag from upstream) needs no allocation.
	switch {
	case isGzip && (ce == "" || ce == "gzip"):
		if ce == "" {
			return "gzip", true
		}
		return ce, true
	case isZstd && (ce == "" || ce == "zstd"):
		if ce == "" {
			return "zstd", true
		}
		return ce, true
	case !isGzip && !isZstd && ce != "gzip":
		return ce, true
	}

	norm := strings.ToLower(strings.TrimSpace(ce))
	switch {
	case isGzip:
		if norm == "" {
			return "gzip", true
		}
		if norm == "gzip" {
			return norm, true
		}
		return norm, false
	case isZstd:
		if norm == "" {
			return "zstd", true
		}
		if norm == "zstd" {
			return norm, true
		}
		return norm, false
	default:
		if norm == "gzip" {
			if looksLikePlaintext(data) {
				// Already decompressed plaintext mislabeled as gzip.
				return "", true
			}
			// Declared gzip but bytes are neither gzip nor plaintext: the tag cannot
			// be trusted, so refuse to cache instead of serving an undecodable body.
			return norm, false
		}
		return norm, true
	}
}

// looksLikePlaintext reports whether the leading bytes look like an uncompressed
// text asset. A single-byte check is not enough because a brotli stream can begin
// with a printable byte (e.g. 0x21); instead we require at least 85% of the first
// 32 bytes to be printable ASCII or whitespace, which real JS/CSS/JSON comfortably
// satisfies while compressed streams do not.
func looksLikePlaintext(data []byte) bool {
	n := len(data)
	if n == 0 {
		return true
	}
	if n > 32 {
		n = 32
	}
	printable := 0
	for i := 0; i < n; i++ {
		b := data[i]
		if b == 0x09 || b == 0x0a || b == 0x0d || (b >= 0x20 && b <= 0x7e) {
			printable++
		}
	}
	return printable*100 >= n*85
}

func (m *Manager) saveRAMInternal(ns, urlPath string, headers map[string]string, data []byte, isProbation bool, validated bool) (*CacheItem, string, string, uint64, opToken, bool) {
	m.persistMu.RLock()
	defer m.persistMu.RUnlock()
	generation := m.generation
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok || len(data) == 0 {
		return nil, "", "", 0, opToken{}, false
	}
	ns = normNS
	ct := getHeader(headers, "content-type")
	if !validated && !IsValidCacheContentWithEncoding(cleanKey, ct, getHeader(headers, "content-encoding"), data) {
		return nil, "", "", 0, opToken{}, false
	}

	filePath, ok := m.resolvePathWithNamespace(ns, cleanKey)
	if !ok {
		return nil, "", "", 0, opToken{}, false
	}

	ce, ceOK := NormalizeContentEncoding(data, getHeader(headers, "content-encoding"))
	if !ceOK {
		// Body bytes contradict the declared Content-Encoding; caching this response
		// would produce an undecodable entry (e.g. gzip bytes with no gzip tag).
		return nil, "", "", 0, opToken{}, false
	}
	etag := getHeader(headers, "etag")
	if etag == "" {
		etag = fmt.Sprintf("\"%x-%x\"", time.Now().Unix(), len(data))
	}
	lastMod := getHeader(headers, "last-modified")

	ramKey := makeRAMKey(ns, cleanKey)
	item := &CacheItem{
		Key:             ramKey,
		Data:            data,
		ContentType:     ct,
		ContentEncoding: ce,
		ETag:            etag,
		LastModified:    lastMod,
		Size:            int64(len(data)),
	}

	shard, canonKey := m.tokenShardFor(ns, cleanKey)
	shard.mu.Lock()
	tok := opToken{
		gen:      generation,
		seq:      shard.seq,
		canonKey: canonKey,
	}

	if m.ramEnabled.Load() {
		if isProbation {
			m.ramCache.SetProbation(ramKey, item)
		} else {
			m.ramCache.Set(ramKey, item)
		}
	}

	// Section V.5: Invalidate old Resident Pool entry when new cache item arrives
	if m.residentPool != nil {
		m.residentPool.Delete(ramKey)
	}
	m.deleteMissingKey(ramKey)

	if ns == "gbf" {
		if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
			altRamKey := makeRAMKey("gbf", altKey)
			if m.ramCache != nil {
				m.ramCache.Delete(altRamKey)
			}
			if m.residentPool != nil {
				m.residentPool.Delete(altRamKey)
			}
			m.deleteMissingKey(altRamKey)
		}
	}
	shard.mu.Unlock()

	return item, cleanKey, filePath, generation, tok, true
}

// SaveRAM saves an asset into RAM (Protected segment) with mandatory IsValidCacheContent validation,
// and enqueues asynchronous disk persistence.
func (m *Manager) SaveRAM(urlPath string, headers map[string]string, data []byte) (*CacheItem, bool) {
	return m.SaveRAMWithNamespace("gbf", urlPath, headers, data)
}

// SaveRAMWithNamespace saves an asset into RAM (Protected segment) with mandatory IsValidCacheContent validation,
// and enqueues asynchronous disk persistence.
func (m *Manager) SaveRAMWithNamespace(ns, urlPath string, headers map[string]string, data []byte) (*CacheItem, bool) {
	return m.saveRAMWithNamespaceAndValidation(ns, urlPath, headers, data, false, false)
}

// SaveRAMValidated saves a pre-validated asset into RAM (Protected segment) and enqueues disk persistence.
// PRECONDITION: The caller MUST have already verified IsValidCacheContent(cleanKey, contentType, data).
// Calling this with unvalidated data violates P0 Byte-for-Byte Integrity and cache safety standards.
// For untrusted/unverified inputs, use SaveRAM or SaveRAMWithNamespace instead.
func (m *Manager) SaveRAMValidated(urlPath string, headers map[string]string, data []byte) (*CacheItem, bool) {
	return m.SaveRAMValidatedWithNamespace("gbf", urlPath, headers, data)
}

// SaveRAMValidatedWithNamespace saves a pre-validated asset into RAM (Protected segment) and enqueues disk persistence.
// PRECONDITION: The caller MUST have already verified IsValidCacheContent(cleanKey, contentType, data).
// This is strictly intended for internal fast paths (such as proxy upstream fetch) where validation
// has already been performed immediately prior to admission, avoiding redundant validation passes.
// For untrusted/unverified inputs, use SaveRAM or SaveRAMWithNamespace instead.
func (m *Manager) SaveRAMValidatedWithNamespace(ns, urlPath string, headers map[string]string, data []byte) (*CacheItem, bool) {
	return m.saveRAMWithNamespaceAndValidation(ns, urlPath, headers, data, false, true)
}

// SavePrefetch saves an asset into RAM (Probationary segment) with mandatory IsValidCacheContent validation,
// and enqueues asynchronous disk persistence.
func (m *Manager) SavePrefetch(urlPath string, headers map[string]string, data []byte) (*CacheItem, bool) {
	return m.SavePrefetchWithNamespace("gbf", urlPath, headers, data)
}

// SavePrefetchWithNamespace saves an asset into RAM (Probationary segment) with mandatory IsValidCacheContent validation,
// and enqueues asynchronous disk persistence.
func (m *Manager) SavePrefetchWithNamespace(ns, urlPath string, headers map[string]string, data []byte) (*CacheItem, bool) {
	return m.saveRAMWithNamespaceAndValidation(ns, urlPath, headers, data, true, false)
}

// SavePrefetchValidated saves a pre-validated asset into RAM (Probationary segment) and enqueues disk persistence.
// PRECONDITION: The caller MUST have already verified IsValidCacheContent(cleanKey, contentType, data).
// Calling this with unvalidated data violates P0 Byte-for-Byte Integrity and cache safety standards.
// For untrusted/unverified inputs, use SavePrefetch or SavePrefetchWithNamespace instead.
func (m *Manager) SavePrefetchValidated(urlPath string, headers map[string]string, data []byte) (*CacheItem, bool) {
	return m.SavePrefetchValidatedWithNamespace("gbf", urlPath, headers, data)
}

// SavePrefetchValidatedWithNamespace saves a pre-validated asset into RAM (Probationary segment) and enqueues disk persistence.
// PRECONDITION: The caller MUST have already verified IsValidCacheContent(cleanKey, contentType, data).
// This is strictly intended for internal fast paths (such as prefetch engine fetch) where validation
// has already been performed immediately prior to admission, avoiding redundant validation passes.
// For untrusted/unverified inputs, use SavePrefetch or SavePrefetchWithNamespace instead.
func (m *Manager) SavePrefetchValidatedWithNamespace(ns, urlPath string, headers map[string]string, data []byte) (*CacheItem, bool) {
	return m.saveRAMWithNamespaceAndValidation(ns, urlPath, headers, data, true, true)
}

func (m *Manager) saveRAMWithNamespaceAndValidation(ns, urlPath string, headers map[string]string, data []byte, isProbation bool, validated bool) (*CacheItem, bool) {
	normNS, normKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil, false
	}
	item, cleanKey, filePath, generation, tok, ok := m.saveRAMInternal(normNS, normKey, headers, data, isProbation, validated)
	if !ok || item == nil {
		return nil, false
	}

	// Guard against enqueuing when manager is stopping/stopped
	select {
	case <-m.stopPersist:
		return item, true
	default:
	}

	// Enqueue async disk persistence (bounded, non-blocking)
	select {
	case m.persistQueue <- &persistTask{
		ns:         normNS,
		cleanKey:   cleanKey,
		filePath:   filePath,
		headers:    headers,
		data:       data,
		generation: generation,
		token:      tok,
	}:
	default:
		// Queue full, drop disk persist without delaying foreground
		m.persistDrops.Add(1)
	}

	return item, true
}

// Save saves an asset into RAM and synchronously persists it to disk,
// enforcing mandatory IsValidCacheContent validation.
func (m *Manager) Save(urlPath string, headers map[string]string, data []byte) bool {
	return m.SaveWithNamespace("gbf", urlPath, headers, data)
}

// SaveWithNamespace saves an asset into RAM and synchronously persists it to disk,
// enforcing mandatory IsValidCacheContent validation.
func (m *Manager) SaveWithNamespace(ns, urlPath string, headers map[string]string, data []byte) bool {
	normNS, normKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return false
	}
	item, cleanKey, filePath, generation, tok, ok := m.saveRAMInternal(normNS, normKey, headers, data, false, false)
	if !ok || item == nil {
		return false
	}
	return m.saveToDiskWithNSAndToken(normNS, cleanKey, filePath, headers, data, generation, tok)
}

func renameWithRetry(src, dst string, maxAttempts int) error {
	var err error
	for i := 0; i < maxAttempts; i++ {
		err = os.Rename(src, dst)
		if err == nil {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

func (m *Manager) saveToDisk(filePath string, headers map[string]string, data []byte, generation uint64) bool {
	m.mu.RLock()
	base := m.cacheBase
	m.mu.RUnlock()
	var tok opToken
	ns, cleanKey, _, ok := resolveDiskFileOwner(base, filePath)
	if ok {
		tok = m.acquireOpTokenWithGen(ns, cleanKey, generation)
	}
	return m.saveToDiskWithNSAndToken(ns, cleanKey, filePath, headers, data, generation, tok)
}

func (m *Manager) saveToDiskWithToken(filePath string, headers map[string]string, data []byte, generation uint64, tok opToken) bool {
	return m.saveToDiskWithNSAndToken("", "", filePath, headers, data, generation, tok)
}

func (m *Manager) saveToDiskWithNSAndToken(ns, cleanKey, filePath string, headers map[string]string, data []byte, generation uint64, tok opToken) bool {
	m.persistMu.RLock()
	defer m.persistMu.RUnlock()
	if generation != m.generation {
		return false
	}

	m.mu.RLock()
	base := m.cacheBase
	m.mu.RUnlock()
	if ns == "" || cleanKey == "" {
		if extNS, extKey, _, ok := resolveDiskFileOwner(base, filePath); ok {
			ns = extNS
			cleanKey = extKey
		}
	}
	normNS := sanitizeNamespace(ns)
	normKey := cleanKey
	if cNS, cKey, ok := canonicalizeNSAndKey(ns, cleanKey); ok {
		normNS = cNS
		normKey = cKey
	}
	ramKey := makeRAMKey(normNS, normKey)

	shard, _ := m.tokenShardFor(normNS, normKey)
	if tok.canonKey != "" {
		shard = m.tokenShardByCanon(tok.canonKey)
		shard.mu.Lock()
		valid := isTokenValidLocked(shard, tok, m.generation)
		shard.mu.Unlock()
		if !valid {
			return false
		}
	}

	dir := filepath.Dir(filePath)
	if err := m.ensureDirCached(dir); err != nil {
		return false
	}

	ce, ceOK := NormalizeContentEncoding(data, getHeader(headers, "content-encoding"))
	if !ceOK {
		return false
	}
	etag := getHeader(headers, "etag")
	if etag == "" {
		etag = fmt.Sprintf("\"%x-%x\"", time.Now().Unix(), len(data))
	}
	lastMod := getHeader(headers, "last-modified")
	ct := getHeader(headers, "content-type")

	pid := os.Getpid()
	ts := time.Now().UnixNano()
	seq := tmpFileSeq.Add(1)
	tmpDataPath := fmt.Sprintf("%s.tmp.%d.%d.%d", filePath, pid, ts, seq)
	if err := os.WriteFile(tmpDataPath, data, 0644); err != nil {
		if os.IsNotExist(err) {
			m.invalidateKnownDir(dir)
			if mkErr := m.ensureDirCached(dir); mkErr == nil {
				err = os.WriteFile(tmpDataPath, data, 0644)
			}
		}
		if err != nil {
			_ = os.Remove(tmpDataPath)
			if ramKey != "" {
				m.deleteDiskMeta(ramKey)
			}
			return false
		}
	}

	shard.mu.Lock()
	defer shard.mu.Unlock()
	if tok.canonKey != "" && !isTokenValidLocked(shard, tok, m.generation) {
		_ = os.Remove(tmpDataPath)
		return false
	}

	m.clearConflictingPhysicalPathState(normNS, normKey)
	isSharedHostsPath := normNS != "gbf" || strings.HasPrefix(normKey, "hosts/")

	if err := renameWithRetry(tmpDataPath, filePath, 3); err != nil {
		_ = os.Remove(tmpDataPath)
		if ramKey != "" {
			m.deleteDiskMeta(ramKey)
		}
		return false
	}

	// Write .ext
	fi, err := os.Stat(filePath)
	var mtimeNano, fileSize int64
	if err == nil {
		mtimeNano = fi.ModTime().UnixNano()
		fileSize = fi.Size()
	} else {
		fileSize = int64(len(data))
		mtimeNano = time.Now().UnixNano()
	}
	meta := diskMeta{
		LastModified:    lastMod,
		ETag:            etag,
		AccessTime:      time.Now().Unix(),
		ContentEncoding: ce,
		ContentType:     ct,
		Version:         1,
		Verified:        true,
		ValidationLevel: CurrentTextValidationLevel,
		Size:            fileSize,
		MTimeNano:       mtimeNano,
		Namespace:       normNS,
	}
	if err := writeDiskExtFile(filePath, meta); err != nil && isSharedHostsPath {
		_ = os.Remove(filePath)
		_ = os.Remove(filePath + ".ext")
		if ramKey != "" {
			m.deleteDiskMeta(ramKey)
		}
		return false
	}

	if ramKey != "" && fi != nil {
		m.setDiskMeta(ramKey, diskMetaEntry{
			mtimeNano:       mtimeNano,
			size:            fileSize,
			contentType:     ct,
			contentEncoding: ce,
			etag:            etag,
			lastModified:    lastMod,
			namespace:       normNS,
			exists:          true,
			hasMeta:         true,
			verified:        true,
			textValidated:   true,
			ceChecked:       true,
		})
	}
	m.clearConflictingPhysicalPathState(normNS, normKey)

	return true
}

// MaxRAMItemSize returns the maximum byte size of a single asset that can be admitted
// into the RAM cache (specifically, a single SLRU shard capacity).
// Assets exceeding this size will not fit into RAM cache and should be persisted
// directly to disk cache.
func (m *Manager) MaxRAMItemSize() int64 {
	if m == nil || !m.ramEnabled.Load() || m.ramCache == nil {
		return 0
	}
	maxBytes := m.ramCache.MaxBytes()
	if maxBytes <= 0 {
		return 16 * 1024 * 1024 // Default fallback: 16 MB
	}
	numShards := int64(m.ramCache.numShards)
	if numShards <= 0 {
		numShards = 1
	}
	shardMax := maxBytes / numShards
	if shardMax <= 0 {
		return 16 * 1024 * 1024
	}
	return shardMax
}

// ResolvePathWithNamespace returns the absolute disk cache path for an asset.
func (m *Manager) ResolvePathWithNamespace(ns, urlPath string) (string, bool) {
	return m.resolvePathWithNamespace(ns, urlPath)
}

// ReadDiskItemData loads raw bytes from disk for the given namespace and URL path.
func (m *Manager) ReadDiskItemData(ns, urlPath string) ([]byte, error) {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil, fmt.Errorf("failed to resolve path for %s", urlPath)
	}
	ns = normNS
	filePath, ok := m.resolvePathWithNamespace(ns, cleanKey)
	if !ok {
		return nil, fmt.Errorf("failed to resolve path for %s", urlPath)
	}
	var data []byte
	var err error
	if checkDiskFileOwnership(ns, cleanKey, filePath) {
		data, err = os.ReadFile(filePath)
	} else {
		err = os.ErrNotExist
	}
	if err != nil && ns == "gbf" {
		if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
			if altPath, ok := m.resolvePathWithNamespace("gbf", altKey); ok && checkDiskFileOwnership("gbf", altKey, altPath) {
				if altData, altErr := os.ReadFile(altPath); altErr == nil {
					return altData, nil
				}
			}
		}
	}
	return data, err
}

// OpenDiskStream opens a file from the disk cache for streaming.
// It verifies that the opened file's actual size and mtime match the previously verified metadata.
// If size or mtime has changed after verification, the cache is treated as invalidated and an error is returned.
// It handles namespace resolution and the "assets/" fallback for the "gbf" namespace.
// The caller is responsible for closing the returned ReadCloser.
func (m *Manager) OpenDiskStream(ns, urlPath string) (io.ReadCloser, int64, error) {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil, 0, fmt.Errorf("failed to resolve path: %s", urlPath)
	}
	ns = normNS
	tok := m.acquireOpToken(ns, cleanKey)

	openFileWithFallback := func(k string) (*os.File, int64, error) {
		p, ok := m.resolvePathWithNamespace(ns, k)
		if !ok {
			return nil, 0, fmt.Errorf("failed to resolve path: %s", k)
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, 0, err
		}
		fi, err := f.Stat()
		if err != nil || fi.IsDir() || fi.Size() == 0 {
			_ = f.Close()
			if fi != nil && fi.Size() == 0 {
				return nil, 0, fmt.Errorf("empty cache file: %s", p)
			}
			return nil, 0, fmt.Errorf("invalid cache file: %s", p)
		}

		actualSize := fi.Size()
		actualMtime := fi.ModTime().UnixNano()
		isSharedHostsPath := ns != "gbf" || strings.HasPrefix(k, "hosts/")
		if isSharedHostsPath {
			m.persistMu.RLock()
			shard := m.tokenShardByCanon(tok.canonKey)
			shard.mu.Lock()
			curFi, sErr := os.Stat(p)
			sameOwner := sErr == nil && !curFi.IsDir() && os.SameFile(fi, curFi) && curFi.Size() == actualSize && curFi.ModTime().UnixNano() == actualMtime && checkDiskFileOwnership(ns, k, p)
			shard.mu.Unlock()
			m.persistMu.RUnlock()
			if !sameOwner {
				_ = f.Close()
				return nil, 0, fmt.Errorf("cache file replaced or ownership changed: %s", p)
			}
		}

		// Requirement 3: Check actual size + mtime against verified metadata.
		// If inconsistent, treat as cache invalidation.
		ramKey := makeRAMKey(ns, k)
		matched := false
		if meta, ok := m.getDiskMeta(ramKey); ok && meta.hasMeta && isDiskMetaTrustworthy(k, meta.verified, meta.textValidated) && (meta.namespace == "" || meta.namespace == ns) {
			if actualSize == meta.size && actualMtime == meta.mtimeNano {
				matched = true
			} else {
				_ = f.Close()
				m.deleteDiskMeta(ramKey)
				return nil, 0, fmt.Errorf("cache file size/mtime modified after verification: %s (size %d vs %d, mtime %d vs %d)", p, actualSize, meta.size, actualMtime, meta.mtimeNano)
			}
		} else if metaBytes, err := os.ReadFile(p + ".ext"); err == nil {
			if extMeta, ok := parseExtFile(metaBytes); ok && isDiskMetaTrustworthy(k, extMeta.Verified, extMeta.ValidationLevel >= CurrentTextValidationLevel) && isDiskFileOwnedByNamespace(ns, k, extMeta, true) {
				if actualSize == extMeta.Size && actualMtime == extMeta.MTimeNano {
					m.persistMu.RLock()
					shard := m.tokenShardByCanon(tok.canonKey)
					shard.mu.Lock()
					valid := isTokenValidLocked(shard, tok, m.generation)
					if valid && isSharedHostsPath {
						if curFi, sErr := os.Stat(p); sErr != nil || curFi.IsDir() || !os.SameFile(fi, curFi) || !checkDiskFileOwnership(ns, k, p) {
							valid = false
						}
					}
					if valid {
						matched = true
						m.setDiskMeta(ramKey, diskMetaEntry{
							mtimeNano:       actualMtime,
							size:            actualSize,
							contentType:     resolveContentType(extMeta.ContentType, p),
							contentEncoding: extMeta.ContentEncoding,
							etag:            extMeta.ETag,
							lastModified:    extMeta.LastModified,
							namespace:       ns,
							exists:          true,
							hasMeta:         true,
							verified:        true,
							textValidated:   extMeta.ValidationLevel >= CurrentTextValidationLevel,
							ceChecked:       extMeta.ContentEncoding != "",
						})
					}
					shard.mu.Unlock()
					m.persistMu.RUnlock()
					if !valid {
						_ = f.Close()
						return nil, 0, fmt.Errorf("cache item invalidated during stream open: %s", p)
					}
				} else {
					_ = f.Close()
					m.deleteDiskMeta(ramKey)
					return nil, 0, fmt.Errorf("cache file size/mtime mismatch with .ext metadata: %s (size %d vs %d, mtime %d vs %d)", p, actualSize, extMeta.Size, actualMtime, extMeta.MTimeNano)
				}
			}
		}

		if !matched && k != cleanKey {
			origKey := makeRAMKey(ns, cleanKey)
			if meta, ok := m.getDiskMeta(origKey); ok && meta.hasMeta && isDiskMetaTrustworthy(cleanKey, meta.verified, meta.textValidated) && (meta.namespace == "" || meta.namespace == ns) {
				if actualSize == meta.size && actualMtime == meta.mtimeNano {
					matched = true
				} else {
					_ = f.Close()
					m.deleteDiskMeta(origKey)
					return nil, 0, fmt.Errorf("cache file size/mtime modified after verification: %s", p)
				}
			}
		}

		if !matched {
			_ = f.Close()
			return nil, 0, fmt.Errorf("cache file has no verified metadata: %s", p)
		}

		return f, actualSize, nil
	}

	f, size, err := openFileWithFallback(cleanKey)
	if err == nil {
		return f, size, nil
	}

	if ns == "gbf" {
		if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
			if altF, altSize, altErr := openFileWithFallback(altKey); altErr == nil {
				return altF, altSize, nil
			}
		}
	}
	return nil, 0, err
}

// Invalidate removes an asset from memory cache and disk metadata, and deletes the cached file from disk.
func (m *Manager) Invalidate(ns, urlPath string) {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return
	}
	ns = normNS

	m.persistMu.RLock()
	shard, canonKey := m.tokenShardFor(ns, cleanKey)
	shard.mu.Lock()

	bumpInvalidateTokenLocked(shard, canonKey)
	m.clearKeyMemoryState(ns, cleanKey)

	if p, ok := m.resolvePathWithNamespace(ns, cleanKey); ok {
		_ = os.Remove(p)
		_ = os.Remove(p + ".ext")
	}

	if ns == "gbf" {
		if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
			if altPath, ok := m.resolvePathWithNamespace("gbf", altKey); ok {
				_ = os.Remove(altPath)
				_ = os.Remove(altPath + ".ext")
			}
		}
	}

	shard.mu.Unlock()
	m.persistMu.RUnlock()

	if m.ramBudget != nil && m.residentPool != nil && m.residentPool.Enabled() {
		m.ramBudget.SyncSLRU(m.ramCache)
	}
	m.invalidateSnapshots("已执行缓存定点失效")
}

// CreateDiskTempFile creates a secure temporary file in the cache directory adjacent to the destination path.
// The file is opened with O_CREATE|os.O_WRONLY|os.O_EXCL.
// Returns the file handle, temporary path, cache generation, and error.
func (m *Manager) CreateDiskTempFile(ns, urlPath string) (*os.File, string, uint64, error) {
	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		return nil, "", 0, fmt.Errorf("failed to resolve path for %s", urlPath)
	}
	ns = normNS

	m.persistMu.RLock()
	defer m.persistMu.RUnlock()
	generation := m.generation
	tok := m.acquireOpTokenWithGen(ns, cleanKey, generation)

	filePath, ok := m.resolvePathWithNamespace(ns, cleanKey)
	if !ok {
		return nil, "", 0, fmt.Errorf("failed to resolve path for %s", urlPath)
	}

	dir := filepath.Dir(filePath)
	if err := m.ensureDirCached(dir); err != nil {
		return nil, "", 0, err
	}

	pid := os.Getpid()
	ts := time.Now().UnixNano()
	seq := tmpFileSeq.Add(1)
	tmpDataPath := fmt.Sprintf("%s.tmp.%d.%d.%d", filePath, pid, ts, seq)

	f, err := os.OpenFile(tmpDataPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0644)
	if err != nil && os.IsNotExist(err) {
		m.invalidateKnownDir(dir)
		if mkErr := m.ensureDirCached(dir); mkErr == nil {
			f, err = os.OpenFile(tmpDataPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0644)
		}
	}
	if err != nil {
		return nil, "", 0, err
	}
	if !m.registerTempFileTokenLocked(tmpDataPath, tok) {
		_ = f.Close()
		_ = os.Remove(tmpDataPath)
		return nil, "", 0, fmt.Errorf("temp file token registration rejected (generation changed or registry full)")
	}
	return f, tmpDataPath, generation, nil
}

// CommitDiskTempFile commits a completed temporary download file to the disk cache atomically.
// It renames the temp file to the final path, writes the .ext metadata file, updates diskMeta,
// and clears any negative cache entry.
func (m *Manager) CommitDiskTempFile(ns, urlPath string, headers map[string]string, tmpFilePath string, totalSize int64, generation uint64) (*CacheItem, bool) {
	m.persistMu.RLock()
	defer m.persistMu.RUnlock()
	tok, hasTok := m.popTempFileToken(tmpFilePath)
	if generation != m.generation {
		_ = os.Remove(tmpFilePath)
		return nil, false
	}

	normNS, cleanKey, ok := canonicalizeNSAndKey(ns, urlPath)
	if !ok {
		_ = os.Remove(tmpFilePath)
		return nil, false
	}
	ns = normNS
	filePath, ok := m.resolvePathWithNamespace(ns, cleanKey)
	if !ok {
		_ = os.Remove(tmpFilePath)
		return nil, false
	}

	shard, _ := m.tokenShardFor(ns, cleanKey)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	if !hasTok || !isTokenValidLocked(shard, tok, m.generation) {
		_ = os.Remove(tmpFilePath)
		return nil, false
	}

	ramKey := makeRAMKey(ns, cleanKey)
	rawCE := getHeader(headers, "content-encoding")
	var head [32]byte
	var nHead int
	f, openErr := os.Open(tmpFilePath)
	if openErr != nil {
		_ = os.Remove(tmpFilePath)
		return nil, false
	}
	nHead, readErr := io.ReadFull(f, head[:])
	_ = f.Close()
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		_ = os.Remove(tmpFilePath)
		return nil, false
	}
	ce, ceOK := NormalizeContentEncoding(head[:nHead], rawCE)
	if !ceOK {
		_ = os.Remove(tmpFilePath)
		return nil, false
	}

	m.clearConflictingPhysicalPathState(ns, cleanKey)
	isSharedHostsPath := ns != "gbf" || strings.HasPrefix(cleanKey, "hosts/")

	if err := renameWithRetry(tmpFilePath, filePath, 3); err != nil {
		_ = os.Remove(tmpFilePath)
		m.deleteDiskMeta(ramKey)
		return nil, false
	}
	etag := getHeader(headers, "etag")
	if etag == "" {
		etag = fmt.Sprintf("\"%x-%x\"", time.Now().Unix(), totalSize)
	}
	lastMod := getHeader(headers, "last-modified")
	ct := getHeader(headers, "content-type")

	// Write .ext
	fi, err := os.Stat(filePath)
	var mtimeNano int64
	if err == nil {
		mtimeNano = fi.ModTime().UnixNano()
	} else {
		mtimeNano = time.Now().UnixNano()
	}
	meta := diskMeta{
		LastModified:    lastMod,
		ETag:            etag,
		AccessTime:      time.Now().Unix(),
		ContentEncoding: ce,
		ContentType:     ct,
		Version:         1,
		Verified:        true,
		ValidationLevel: CurrentTextValidationLevel,
		Size:            totalSize,
		MTimeNano:       mtimeNano,
		Namespace:       ns,
	}
	if err := writeDiskExtFile(filePath, meta); err != nil && isSharedHostsPath {
		_ = os.Remove(filePath)
		_ = os.Remove(filePath + ".ext")
		m.deleteDiskMeta(ramKey)
		return nil, false
	}

	if fi != nil {
		m.setDiskMeta(ramKey, diskMetaEntry{
			mtimeNano:       mtimeNano,
			size:            fi.Size(),
			contentType:     ct,
			contentEncoding: ce,
			etag:            etag,
			lastModified:    lastMod,
			namespace:       ns,
			exists:          true,
			hasMeta:         true,
			verified:        true,
			textValidated:   true,
			ceChecked:       true,
		})
	}
	m.clearConflictingPhysicalPathState(ns, cleanKey)

	m.ramCache.Delete(ramKey)
	if m.residentPool != nil {
		m.residentPool.Delete(ramKey)
	}
	m.deleteMissingKey(ramKey)

	if ns == "gbf" {
		if altKey, hasAlt := gbfFallbackCleanKey(cleanKey); hasAlt {
			altRamKey := makeRAMKey("gbf", altKey)
			m.ramCache.Delete(altRamKey)
			if m.residentPool != nil {
				m.residentPool.Delete(altRamKey)
			}
			m.deleteMissingKey(altRamKey)
		}
	}

	item := &CacheItem{
		Key:             ramKey,
		ContentType:     ct,
		ContentEncoding: ce,
		ETag:            etag,
		LastModified:    lastMod,
		Size:            totalSize,
	}

	return item, true
}

func (m *Manager) markMissing(ramKey string) {
	shard := m.missingShard(ramKey)
	shard.mu.Lock()
	shard.items[ramKey] = struct{}{}
	if len(shard.items) > 256 {
		shard.items = make(map[string]struct{})
	}
	shard.mu.Unlock()
}

func (m *Manager) ClearRAM() {
	m.ramCache.Clear()
}

// (testBeforeClearAllRemoveHook moved to Manager field beforeClearAllRemoveHook)

func (m *Manager) ClearAll() (int, int64, int) {
	deleted, freed, skipped, _ := m.ClearAllWithError()
	return deleted, freed, skipped
}

// ClearAllWithError reports a rejected root or filesystem failure so the control API
// cannot confuse a safety refusal with a successful empty-cache clear.
func (m *Manager) ClearAllWithError() (int, int64, int, error) {
	m.persistMu.Lock()
	defer m.persistMu.Unlock()
	m.mu.RLock()
	base := m.cacheBase
	m.mu.RUnlock()

	// Validate and pin the root before changing RAM, Boost, or cache generations.
	if err := m.ValidateDestructiveCacheDir(); err != nil {
		return 0, 0, 0, err
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		if !os.IsNotExist(err) {
			return 0, 0, 0, err
		}
		// A missing cache directory contains no disk entries. Preserve the legacy
		// behavior of clearing in-memory state without creating a new directory.
		m.generation++
		m.ClearRAM()
		m.DisableBoost()
		m.resetVolatileState("已执行全盘清空")
		return 0, 0, 0, nil
	}
	defer root.Close()

	m.generation++
	m.ClearRAM()
	m.DisableBoost()

	var deletedFiles int
	var freedBytes int64
	var skippedFiles int

	hasRootMarker := hasRootMarkerInRoot(root)
	affectedDirs := make(map[string]struct{})

	recordAffectedDir := func(fileRel string) {
		for dir := filepath.Dir(fileRel); dir != "." && dir != "" && dir != "/"; dir = filepath.Dir(dir) {
			if IsConfirmedCacheDirectory(filepath.ToSlash(dir)) {
				affectedDirs[dir] = struct{}{}
			}
		}
	}

	removeEntry := func(targetRel string, origFi os.FileInfo) bool {
		if m.beforeClearHook != nil {
			m.beforeClearHook(targetRel)
		}
		if curFi, err := root.Lstat(targetRel); err == nil && curFi.Mode().IsRegular() && (origFi == nil || (os.SameFile(origFi, curFi) &&
			curFi.Size() == origFi.Size() && curFi.ModTime().UnixNano() == origFi.ModTime().UnixNano())) && root.Remove(targetRel) == nil {
			deletedFiles++
			freedBytes += curFi.Size()
			recordAffectedDir(targetRel)
			return true
		}
		return false
	}

	_ = filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == base {
			return nil
		}
		rel, err := filepath.Rel(base, p)
		if err != nil || rel == "" || rel == "." || strings.HasPrefix(rel, "..") || d.IsDir() {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if slashRel == RootMarkerFileName || slashRel == MetaIndexFileName || config.IsSystemJunk(filepath.Base(p)) {
			return nil
		}
		entryFi, lstatErr := root.Lstat(rel)
		if lstatErr != nil || !entryFi.Mode().IsRegular() {
			if lstatErr == nil || !os.IsNotExist(lstatErr) {
				skippedFiles++
			}
			return nil
		}

		if (strings.Contains(slashRel, ".tmp.") && IsAcceleratorTempFile(slashRel) && !m.isActiveTempFileLocked(p)) ||
			(strings.Contains(slashRel, ".quarantine.") && IsAcceleratorQuarantineFile(slashRel)) {
			if removeEntry(rel, entryFi) {
				return nil
			}
		} else if !strings.HasSuffix(slashRel, ".ext") && isConfirmedCacheFileInRoot(root, rel, entryFi, hasRootMarker) {
			if removeEntry(rel, entryFi) {
				extRel := rel + ".ext"
				if extFi, err := root.Lstat(extRel); err == nil && extFi.Mode().IsRegular() && removeEntry(extRel, extFi) {
					return nil
				}
			}
		}
		skippedFiles++
		return nil
	})

	absBase, realBase := base, base
	if abs, err := filepath.Abs(base); err == nil {
		absBase, realBase = abs, abs
	}
	if real, err := filepath.EvalSymlinks(absBase); err == nil {
		realBase = real
	}
	expectedRootFi, _ := os.Stat(absBase)

	dirs := make([]string, 0, len(affectedDirs))
	for d := range affectedDirs {
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, relDir := range dirs {
		_, _, _ = removeVerifiedEmptyDir(absBase, realBase, expectedRootFi, nil, filepath.Join(base, relDir), m.beforeUnlinkHook)
	}

	_ = root.Remove(MetaIndexFileName)
	m.resetVolatileState("已执行全盘清空")

	return deletedFiles, freedBytes, skippedFiles, nil
}

func (m *Manager) Stats() (items int, bytes int64) {
	return m.ramCache.Stats()
}

type AuditProgress struct {
	Scanned   int  `json:"scanned"`
	Healthy   int  `json:"healthy"`
	Corrupted int  `json:"corrupted"`
	Done      bool `json:"done"`
}

type SlimProgress struct {
	CurrentDir   string `json:"current_dir"`
	CurrentIdx   int    `json:"current_idx"`
	TotalDirs    int    `json:"total_dirs"`
	DeletedFiles int    `json:"deleted_files"`
	FreedBytes   int64  `json:"freed_bytes"`
	Done         bool   `json:"done"`
}

// readRootHead reads at most n leading bytes of rel through the confined root,
// returning whatever is available for short files.
func readRootHead(root *os.Root, rel string, n int) ([]byte, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	return buf[:read], nil
}

// evictCorruptedDiskMetaFile safely evicts a corrupted disk file discovered during metadata
// probing only if its token, size, mtime, and ownership still match what was probed, preventing
// TOCTOU deletion of a freshly rewritten healthy asset.
func (m *Manager) evictCorruptedDiskMetaFile(ns, cleanKey, filePath string, mtimeNano, size int64, tok opToken, isSharedHostsPath bool) {
	m.persistMu.RLock()
	shard := m.tokenShardByCanon(tok.canonKey)
	shard.mu.Lock()
	defer func() {
		shard.mu.Unlock()
		m.persistMu.RUnlock()
	}()
	if !isTokenValidLocked(shard, tok, m.generation) {
		return
	}
	if curFi, sErr := os.Stat(filePath); sErr != nil || curFi.IsDir() || curFi.Size() != size || curFi.ModTime().UnixNano() != mtimeNano {
		return
	}
	if isSharedHostsPath && !checkDiskFileOwnership(ns, cleanKey, filePath) {
		return
	}
	bumpInvalidateTokenLocked(shard, tok.canonKey)
	m.clearKeyMemoryState(ns, cleanKey)
	if m.autoRepair.Load() {
		_ = os.Remove(filePath)
		_ = os.Remove(filePath + ".ext")
	}
}

// probeDiskBodyMeta reads the file once when either Content-Encoding is unchecked (ce == "")
// or a legacy text asset has not yet passed NUL-byte validation (needTextCheck == true).
// When ce is already present and needTextCheck is false no file I/O happens.
// Delegates body validation to validateOpenedCacheStream (single source of truth) and
// distinguishes transient I/O errors (cacheStreamIOError) from proven corruption.
func (m *Manager) probeDiskBodyMeta(cleanKey, filePath, ce string, needTextCheck bool) (string, bool, cacheStreamCheckStatus) {
	if ce != "" && !needTextCheck {
		return ce, true, cacheStreamOK
	}
	if m != nil {
		m.ceBodyProbes.Add(1)
	}
	f, err := os.Open(filePath)
	if err != nil {
		return ce, false, cacheStreamIOError
	}
	defer f.Close()
	var head [512]byte
	n, rErr := io.ReadFull(f, head[:])
	if rErr != nil && rErr != io.EOF && rErr != io.ErrUnexpectedEOF {
		return ce, false, cacheStreamIOError
	}
	if n == 0 {
		return ce, false, cacheStreamCorrupted
	}
	normCE := ce
	if ce == "" {
		if norm, ok := NormalizeContentEncoding(head[:n], ce); ok {
			normCE = norm
		}
	}
	if !needTextCheck {
		return normCE, true, cacheStreamOK
	}
	return normCE, true, validateOpenedCacheStream(strings.ToLower(cleanKey), normCE, head[:n], rErr, f)
}

func readExtContentEncodingInRoot(root *os.Root, rel string) string {
	extBytes, err := root.ReadFile(rel + ".ext")
	if err != nil {
		return ""
	}
	meta, ok := parseExtFile(extBytes)
	if !ok {
		return ""
	}
	return meta.ContentEncoding
}

// auditEncodingTag compares the persisted Content-Encoding tag with the body magic.
// conflict=true means the body contradicts a non-empty tag and the entry must be
// evicted; repairedCE!="" means the tag was missing or wrong while the body is
// intact, and the .ext has been rewritten in place.
func (m *Manager) auditEncodingTag(root *os.Root, rel, absPath string) (conflict bool, repairedCE string) {
	head, err := readRootHead(root, rel, 32)
	if err != nil || len(head) == 0 {
		return false, ""
	}
	extBytes, err := root.ReadFile(rel + ".ext")
	if err != nil {
		return false, ""
	}
	meta, ok := parseExtFile(extBytes)
	if !ok {
		return false, ""
	}
	norm, ok := NormalizeContentEncoding(head, meta.ContentEncoding)
	if !ok {
		return true, ""
	}
	if norm != meta.ContentEncoding {
		meta.ContentEncoding = norm
		meta.AccessTime = time.Now().Unix()
		if err := writeDiskExtFile(absPath, meta); err != nil {
			return false, ""
		}
		return false, norm
	}
	return false, ""
}

func (m *Manager) AuditAndRepairWithProgress(progressCb func(p AuditProgress), cancelCh <-chan struct{}) map[string]interface{} {
	if err := m.ValidateDestructiveCacheDir(); err != nil {
		return map[string]interface{}{
			"ok": false, "code": "CACHE_DIR_REQUIRES_RELOCATION",
			"error": err.Error(), "destructive_operations_blocked": true,
		}
	}
	m.mu.RLock()
	base := m.cacheBase
	m.mu.RUnlock()
	if _, err := os.Lstat(base); os.IsNotExist(err) {
		if progressCb != nil {
			progressCb(AuditProgress{Done: true})
		}
		return map[string]interface{}{
			"scanned": 0, "healthy": 0, "corrupted": 0, "skipped": 0,
			"unverified_corrupted": 0, "temp_files_removed": 0,
			"cancelled": false, "ok": true,
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return map[string]interface{}{"ok": false, "error": err.Error()}
	}
	defer root.Close()
	hasRootMarker := hasRootMarkerInRoot(root)

	scanned, corrupted, healthy, skipped := 0, 0, 0, 0
	unverifiedCorrupted := 0
	tempFilesRemoved := 0
	encodingRepaired := 0
	cancelled := false
	emitProgress := func(done bool) {
		if progressCb != nil {
			progressCb(AuditProgress{Scanned: scanned, Healthy: healthy, Corrupted: corrupted, Done: done})
		}
	}
	_ = filepath.WalkDir(base, func(p string, d os.DirEntry, walkErr error) error {
		select {
		case <-cancelCh:
			cancelled = true
			return filepath.SkipAll
		default:
		}
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			skipped++
			return nil
		}
		rel, relErr := filepath.Rel(base, p)
		if relErr != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			skipped++
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if slashRel == RootMarkerFileName || slashRel == MetaIndexFileName || config.IsSystemJunk(filepath.Base(p)) ||
			strings.Contains(slashRel, ".quarantine") || strings.HasSuffix(slashRel, ".ext") {
			return nil
		}
		walkInfo, infoErr := d.Info()
		if infoErr != nil || !walkInfo.Mode().IsRegular() {
			skipped++
			return nil
		}
		if strings.Contains(slashRel, ".tmp.") {
			// A valid marker plus the exact temp-file writer grammar is required.
			if !hasRootMarker || !IsAcceleratorTempFile(slashRel) {
				skipped++
				return nil
			}
			scanned++
			m.persistMu.Lock()
			if !m.isActiveTempFileLocked(p) {
				if cur, err := root.Lstat(rel); err == nil && cur.Mode().IsRegular() && os.SameFile(walkInfo, cur) {
					if root.Remove(rel) == nil {
						tempFilesRemoved++
					}
				}
			}
			m.persistMu.Unlock()
			if scanned%500 == 0 {
				emitProgress(false)
			}
			return nil
		}

		rootInfo, statErr := root.Lstat(rel)
		if statErr != nil || !rootInfo.Mode().IsRegular() || !os.SameFile(walkInfo, rootInfo) {
			skipped++
			return nil
		}
		if !isConfirmedCacheFileInRoot(root, rel, rootInfo, hasRootMarker) {
			skipped++
			return nil
		}
		ns, cleanKey, _, owned := resolveDiskFileOwner(base, p)
		if !owned {
			skipped++
			return nil
		}
		scanned++

		if strings.HasSuffix(slashRel, "set-error-handler.js") {
			m.persistMu.Lock()
			current, currentErr := root.Lstat(rel)
			quarantined := false
			if currentErr == nil && current.Mode().IsRegular() && os.SameFile(rootInfo, current) {
				quarantined = m.CheckAndQuarantineTamperedJS(p)
			}
			if quarantined {
				corrupted++
				shard, canonKey := m.tokenShardFor(ns, cleanKey)
				shard.mu.Lock()
				bumpInvalidateTokenLocked(shard, canonKey)
				m.clearKeyMemoryState(ns, cleanKey)
				shard.mu.Unlock()
			}
			m.persistMu.Unlock()
			if quarantined {
				if scanned%500 == 0 {
					emitProgress(false)
				}
				return nil
			}
		}

		extCE := readExtContentEncodingInRoot(root, rel)
		isBad := walkInfo.Size() == 0 || !IsValidCacheFileWithEncoding(p, "", extCE, p)

		// CE/body consistency is orthogonal to content corruption: a structurally
		// valid asset can still carry a missing or contradictory Content-Encoding
		// tag, which would be served as an undecodable stream. Enforce the same
		// invariant here that the write and load paths enforce.
		if !isBad {
			if conflict, repairedCE := m.auditEncodingTag(root, rel, p); conflict {
				isBad = true
			} else if repairedCE != "" {
				encodingRepaired++
			}
		}

		if isBad {
			m.persistMu.Lock()
			shard, canonKey := m.tokenShardFor(ns, cleanKey)
			shard.mu.Lock()
			if cur, err := root.Lstat(rel); err == nil && cur.Mode().IsRegular() && os.SameFile(rootInfo, cur) {
				extRel := rel + ".ext"
				extInfo, extErr := root.Lstat(extRel)
				if root.Remove(rel) == nil {
					bumpInvalidateTokenLocked(shard, canonKey)
					m.clearKeyMemoryState(ns, cleanKey)
					corrupted++
					if extErr == nil && extInfo.Mode().IsRegular() {
						_ = root.Remove(extRel)
					}
				}
			} else {
				skipped++
			}
			shard.mu.Unlock()
			m.persistMu.Unlock()
		} else {
			healthy++
			if hasTextAssetExtension(cleanKey) {
				m.markDiskMetaProbed(makeRAMKey(ns, cleanKey), rootInfo.ModTime().UnixNano(), rootInfo.Size(), "", false, true)
			}
		}
		if scanned%500 == 0 {
			emitProgress(false)
		}
		return nil
	})
	if corrupted > 0 {
		if m.ramBudget != nil && m.residentPool != nil && m.residentPool.Enabled() {
			m.ramBudget.SyncSLRU(m.ramCache)
		}
		m.invalidateSnapshots("缓存体检清理了已确认归属的损坏文件")
	}
	emitProgress(true)
	return map[string]interface{}{
		"scanned": scanned, "healthy": healthy, "corrupted": corrupted,
		"unverified_corrupted": unverifiedCorrupted,
		"temp_files_removed":   tempFilesRemoved,
		"encoding_repaired":    encodingRepaired,
		"skipped":              skipped, "cancelled": cancelled, "ok": true,
	}
}

func (m *Manager) AuditAndRepair() map[string]interface{} {
	return m.AuditAndRepairWithProgress(nil, nil)
}

func (m *Manager) PruneStaleVersionsWithProgress(keepCount int, progressCb func(p SlimProgress), cancelCh <-chan struct{}) (int, int, int64) {
	if keepCount <= 0 {
		keepCount = DefaultVersionKeep
	}
	res, err := m.PruneStaleVersionsDetailed(keepCount, "", progressCb, cancelCh)
	if err != nil || res == nil {
		return 0, 0, 0
	}
	return res.DeletedDirs, res.DeletedFiles, res.FreedBytes
}

func (m *Manager) PruneStaleVersions(keepCount int) (int, int, int64) {
	return m.PruneStaleVersionsWithProgress(keepCount, nil, nil)
}

type warmupCandidate struct {
	ns       string
	cleanKey string
	size     int64
	recency  int64
	version  int64
	tier     int
}

func extractWarmupVersion(cleanLower string) int64 {
	var rest string
	if strings.HasPrefix(cleanLower, "assets/") {
		rest = cleanLower[7:]
	} else if strings.HasPrefix(cleanLower, "assets_en/") {
		rest = cleanLower[10:]
	} else if strings.HasPrefix(cleanLower, "assets_jp/") {
		rest = cleanLower[10:]
	} else {
		return 0
	}
	slashIdx := strings.IndexByte(rest, '/')
	if slashIdx <= 0 || slashIdx > 18 {
		return 0
	}
	vStr := rest[:slashIdx]
	for i := 0; i < len(vStr); i++ {
		if vStr[i] < '0' || vStr[i] > '9' {
			return 0
		}
	}
	v, err := strconv.ParseInt(vStr, 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func classifyWarmupTier(cleanLower string, version int64, topVersions map[int64]bool) int {
	isCoreExt := strings.HasSuffix(cleanLower, ".js") ||
		strings.HasSuffix(cleanLower, ".css") ||
		strings.HasSuffix(cleanLower, ".json") ||
		strings.HasSuffix(cleanLower, ".woff2") ||
		strings.HasSuffix(cleanLower, ".woff")

	isAnimScript := strings.Contains(cleanLower, "/cjs/") || strings.Contains(cleanLower, "/model/manifest/")
	isCoreUI := strings.Contains(cleanLower, "/img/sp/ui/") ||
		strings.Contains(cleanLower, "/img/sp/assets/") ||
		strings.Contains(cleanLower, "/img/sp/css_img/")

	score := 100
	if isCoreExt && !isAnimScript {
		score = 300
		if version == 0 || topVersions[version] {
			score += 100
		}
	} else if isAnimScript || isCoreUI {
		score = 200
		if version == 0 || topVersions[version] {
			score += 50
		}
	} else if version == 0 || topVersions[version] {
		score += 20
	}
	return score
}

func (m *Manager) Warmup(maxItems int) int {
	if maxItems <= 0 {
		maxItems = 1500
	}
	m.waitMetaIndexLoad(1500 * time.Millisecond)

	m.mu.RLock()
	base := m.cacheBase
	m.mu.RUnlock()

	var candidates []warmupCandidate
	versionSet := make(map[int64]struct{}, 32)

	if m.metaIndexLoaded.Load() && m.diskMetaCount() > 0 {
		for i := range m.diskMetaShards {
			shard := &m.diskMetaShards[i]
			shard.mu.RLock()
			for ramKey, meta := range shard.items {
				if !meta.exists || !meta.hasMeta || meta.size <= 0 || meta.size > MaxDiskDirectReadSize {
					continue
				}
				ns := sanitizeNamespace(meta.namespace)
				cleanKey := ramKey
				if ns != "gbf" {
					prefix := ns + "\x00"
					if strings.HasPrefix(ramKey, prefix) {
						cleanKey = ramKey[len(prefix):]
					}
				}
				cleanLower := strings.ToLower(cleanKey)
				ver := extractWarmupVersion(cleanLower)
				if ver > 0 {
					versionSet[ver] = struct{}{}
				}
				recency := meta.mtimeNano
				if atNano := meta.accessTime * int64(time.Second); atNano > recency {
					recency = atNano
				}
				candidates = append(candidates, warmupCandidate{
					ns:       ns,
					cleanKey: cleanKey,
					size:     meta.size,
					recency:  recency,
					version:  ver,
				})
			}
			shard.mu.RUnlock()
		}
	} else {
		_ = filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			baseName := d.Name()
			if baseName == RootMarkerFileName || baseName == MetaIndexFileName || config.IsSystemJunk(baseName) {
				return nil
			}
			if strings.HasSuffix(p, ".ext") || strings.Contains(p, ".tmp.") || IsAcceleratorQuarantineFile(p) {
				return nil
			}
			info, err := d.Info()
			if err != nil || info.Size() == 0 || info.Size() > MaxDiskDirectReadSize {
				return nil
			}
			ns, cleanKey, _, ok := resolveDiskFileOwner(base, p)
			if !ok {
				return nil
			}
			ver := extractWarmupVersion(strings.ToLower(cleanKey))
			if ver > 0 {
				versionSet[ver] = struct{}{}
			}
			candidates = append(candidates, warmupCandidate{
				ns:       ns,
				cleanKey: cleanKey,
				size:     info.Size(),
				recency:  info.ModTime().UnixNano(),
				version:  ver,
			})
			return nil
		})
	}

	if len(candidates) == 0 {
		return 0
	}

	topVersions := make(map[int64]bool, 3)
	if len(versionSet) > 0 {
		vers := make([]int64, 0, len(versionSet))
		for v := range versionSet {
			vers = append(vers, v)
		}
		sort.Slice(vers, func(i, j int) bool { return vers[i] > vers[j] })
		for i := 0; i < len(vers) && i < 3; i++ {
			topVersions[vers[i]] = true
		}
	}

	for i := range candidates {
		candidates[i].tier = classifyWarmupTier(strings.ToLower(candidates[i].cleanKey), candidates[i].version, topVersions)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].tier != candidates[j].tier {
			return candidates[i].tier > candidates[j].tier
		}
		return candidates[i].recency > candidates[j].recency
	})

	var budgetLimit int64
	if m.ramCache != nil {
		if maxBytes := m.ramCache.MaxBytes(); maxBytes > 0 {
			budgetLimit = (maxBytes * 4) / 5
		}
	}

	loaded := 0
	var loadedBytes int64
	for _, c := range candidates {
		if loaded >= maxItems {
			break
		}
		if budgetLimit > 0 && loadedBytes+c.size > budgetLimit {
			continue
		}
		if item, _ := m.GetWithNamespace(c.ns, c.cleanKey); item != nil {
			loaded++
			loadedBytes += c.size
		}
	}
	return loaded
}
