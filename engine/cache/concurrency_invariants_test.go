package cache

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestResidentPool_ResetForGenNeverRewindsOrReenables(t *testing.T) {
	budget := NewRAMBudget(4 * 1024 * 1024)
	pool := NewResidentPool(budget)

	workerGen := pool.NextGeneration()
	pool.Disable(0)
	genAfterDisable := pool.Generation()

	// Stale ResetForGen must NOT rewind generation or re-enable pool.
	pool.ResetForGen(workerGen)
	if pool.Enabled() {
		t.Fatalf("stale ResetForGen(%d) re-enabled pool after Disable (gen=%d)", workerGen, genAfterDisable)
	}
	if pool.Generation() != genAfterDisable {
		t.Fatalf("stale ResetForGen(%d) rewound generation from %d to %d", workerGen, genAfterDisable, pool.Generation())
	}

	// Disable with a lower non-zero gen must still advance monotonically.
	pool.Disable(workerGen)
	if pool.Generation() <= genAfterDisable {
		t.Fatalf("Disable(%d) did not advance generation past %d (got %d)", workerGen, genAfterDisable, pool.Generation())
	}
}

func TestRAMBudget_SubShardRemainingDisablesSLRUAdmission(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, 1) // 1 MiB total budget, 16-shard SLRU
	defer mgr.Close()

	pool := mgr.ResidentPool()
	budget := mgr.RAMBudget()
	gen := pool.NextGeneration()
	pool.ResetForGen(gen)

	const total = int64(1 * 1024 * 1024)
	if !pool.TryAcquireBudget(total-10, gen) {
		t.Fatal("expected TryAcquireBudget(total-10) to succeed on empty SLRU")
	}

	if got := mgr.MaxRAMItemSize(); got != 0 {
		t.Fatalf("expected MaxRAMItemSize()==0 when per-shard SLRU budget is 0, got %d", got)
	}

	// New SaveRAM must not grow SLRU past 0 bytes (disk persistence still works).
	payload := bytes.Repeat([]byte("a"), 256*1024)
	if _, ok := mgr.SaveRAM("/assets/overflow.txt", map[string]string{"content-type": "text/plain"}, payload); !ok {
		t.Fatal("SaveRAM should still succeed for disk persistence when SLRU capacity is 0")
	}
	if slruBytes := budget.SLRUActualBytes(); slruBytes != 0 {
		t.Fatalf("expected SLRUActualBytes()==0 when per-shard capacity is 0, got %d", slruBytes)
	}
	okBudget, resBytes, slruBytes, totalBudget := budget.ValidateUnifiedBudget()
	if !okBudget {
		t.Fatalf("unified budget violated: res=%d slru=%d total=%d", resBytes, slruBytes, totalBudget)
	}
}

func TestLRUCache_ZeroCapacityEvictsAndRejectsAdmission(t *testing.T) {
	c := NewLRUCache(16 * 1024 * 1024) // 16 shards
	item := &CacheItem{Key: "k1", Data: bytes.Repeat([]byte("x"), 1024), Size: 1024}
	c.Set("k1", item)
	if c.TotalBytes() != 1024 {
		t.Fatalf("expected 1024 bytes, got %d", c.TotalBytes())
	}

	// Shrink to sub-16 bytes => perShard == 0 => must evict k1 and reject new entries.
	c.SetMaxBytes(10)
	if c.TotalBytes() != 0 {
		t.Fatalf("expected 0 bytes after SetMaxBytes(10) on 16-shard cache, got %d", c.TotalBytes())
	}
	c.Set("k2", &CacheItem{Key: "k2", Data: bytes.Repeat([]byte("y"), 1024), Size: 1024})
	if c.TotalBytes() != 0 {
		t.Fatalf("expected new admission rejected when per-shard maxBytes==0, got %d", c.TotalBytes())
	}

	// Zero-size entry must also be rejected when capacity is 0.
	c.Set("k0", &CacheItem{Key: "k0", Data: nil, Size: 0})
	if c.Contains("k0") {
		t.Fatalf("expected zero-size entry rejected when per-shard maxBytes==0")
	}

	// Pre-existing zero-size entry inserted while capacity > 0 must be evicted when shrunk to 0.
	c.SetMaxBytes(16 * 1024 * 1024)
	c.Set("k0_existing", &CacheItem{Key: "k0_existing", Data: nil, Size: 0})
	if !c.Contains("k0_existing") {
		t.Fatalf("expected zero-size entry accepted while capacity > 0")
	}
	c.SetMaxBytes(0)
	if c.Contains("k0_existing") {
		t.Fatalf("expected existing zero-size entry evicted after SetMaxBytes(0)")
	}
	c.SetMaxBytes(16 * 1024 * 1024)
	c.Set("k0_subshard", &CacheItem{Key: "k0_subshard", Data: nil, Size: 0})
	c.SetMaxBytes(10) // perShard == 0 on 16-shard cache
	if c.Contains("k0_subshard") {
		t.Fatalf("expected existing zero-size entry evicted when per-shard capacity shrinks to 0")
	}

	// NewLRUCache(0) must also disable admission instead of acting unlimited.
	zero := NewLRUCache(0)
	zero.Set("z", item)
	if zero.TotalBytes() != 0 || zero.Contains("z") {
		t.Fatalf("expected NewLRUCache(0) to reject admission, got bytes=%d", zero.TotalBytes())
	}
}

func TestSaveRAM_BumpsInvalidateTokenAndBlocksStaleBackfill(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, 16)
	defer mgr.Close()

	key := "/assets/token_race.txt"
	headers := map[string]string{"content-type": "text/plain"}
	v1 := []byte("version-1-data")
	v2 := []byte("version-2-data-newer")

	if !mgr.Save(key, headers, v1) {
		t.Fatal("failed to save v1")
	}

	// Simulate Boost or slow disk reader capturing opToken while V1 is current.
	_, cleanKey, ok := canonicalizeNSAndKey("gbf", key)
	if !ok {
		t.Fatal("canonicalize failed")
	}
	staleTok := mgr.acquireOpToken("gbf", cleanKey)

	// A stale CommitDiskTempFile created before SaveRAM(v2) must be rejected and preserve V2 in RAM.
	tmpFile, tmpPath, gen, err := mgr.CreateDiskTempFile("gbf", key)
	if err != nil {
		t.Fatalf("CreateDiskTempFile failed: %v", err)
	}
	if _, err := tmpFile.Write(v1); err != nil {
		tmpFile.Close()
		t.Fatal(err)
	}
	_ = tmpFile.Close()

	// Foreground SaveRAM writes newer V2 (must bump invalidate token!).
	if _, ok := mgr.SaveRAM(key, headers, v2); !ok {
		t.Fatal("SaveRAM v2 failed")
	}

	if mgr.isOpTokenValid(staleTok) {
		t.Fatalf("expected stale token from before SaveRAM(v2) to be invalidated")
	}

	if got, _ := mgr.CommitDiskTempFile("gbf", key, headers, tmpPath, int64(len(v1)), gen); got != nil {
		t.Fatalf("expected stale CommitDiskTempFile with pre-SaveRAM token to be rejected")
	}
	if item, src := mgr.GetWithNamespace("gbf", key); item == nil || !bytes.Equal(item.Data, v2) {
		t.Fatalf("expected V2 preserved (src=%s), got %v", src, item)
	}
	_ = os.Remove(tmpPath)
}

func TestCommitDiskTempFile_BumpsInvalidateToken(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, 16)
	defer mgr.Close()

	key := "/assets/commit_token.txt"
	headers := map[string]string{"content-type": "text/plain"}
	_, cleanKey, ok := canonicalizeNSAndKey("gbf", key)
	if !ok {
		t.Fatal("canonicalize failed")
	}

	// Slow reader acquires token before CommitDiskTempFile finishes.
	staleTok := mgr.acquireOpToken("gbf", cleanKey)

	tmpFile, tmpPath, gen, err := mgr.CreateDiskTempFile("gbf", key)
	if err != nil {
		t.Fatalf("CreateDiskTempFile failed: %v", err)
	}
	body := []byte("committed-disk-v2")
	if _, err := tmpFile.Write(body); err != nil {
		tmpFile.Close()
		t.Fatal(err)
	}
	_ = tmpFile.Close()

	item, ok := mgr.CommitDiskTempFile("gbf", key, headers, tmpPath, int64(len(body)), gen)
	if !ok || item == nil {
		t.Fatalf("expected CommitDiskTempFile to succeed")
	}
	if mgr.isOpTokenValid(staleTok) {
		t.Fatalf("expected pre-commit token to be invalidated after CommitDiskTempFile")
	}
}

func TestMetaIndex_StaleLoadDoesNotClobberCompleteFlag(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, 16)
	defer mgr.Close()

	key := "/assets/meta_gen.txt"
	if !mgr.Save(key, map[string]string{"content-type": "text/plain"}, []byte("meta-body")) {
		t.Fatal("save failed")
	}
	mgr.metaIndexComplete.Store(true)
	if err := mgr.SaveMetaIndex(); err != nil {
		t.Fatalf("SaveMetaIndex failed: %v", err)
	}
	indexPath := filepath.Join(dir, MetaIndexFileName)
	if _, err := os.Stat(indexPath); err != nil {
		t.Fatalf("expected meta index file at %s: %v", indexPath, err)
	}

	// Verify generation mismatch guard works before reading/applying complete flag.
	mgr.persistMu.Lock()
	staleGen := mgr.generation
	mgr.generation++
	mgr.metaIndexComplete.Store(false)
	mgr.persistMu.Unlock()

	if loaded := mgr.loadMetaIndexFromBase(dir, staleGen); loaded != 0 {
		t.Fatalf("expected 0 entries loaded for stale gen, got %d", loaded)
	}
	if mgr.metaIndexComplete.Load() {
		t.Fatalf("expected metaIndexComplete to remain false for stale generation load")
	}
	if mgr.metaIndexLoaded.Load() {
		t.Fatalf("expected metaIndexLoaded to remain false for stale generation load")
	}
}

func TestResidentPool_ApplyTotalBudgetShrinksInSinglePass(t *testing.T) {
	slru := NewLRUCache(16 * 1024 * 1024)
	budget := NewRAMBudget(16*1024*1024, slru)
	pool := NewResidentPool(budget)

	gen := pool.StartGeneration()
	if !pool.TryAcquireBudget(10*1024*1024, gen) {
		t.Fatal("expected TryAcquireBudget(10MB) to succeed")
	}
	newTotal := int64(4 * 1024 * 1024)
	pool.ApplyTotalBudget(newTotal, slru)

	if pool.Enabled() {
		t.Fatal("expected pool disabled when shrinking below resident bytes")
	}
	if got := budget.ResidentBytes(); got != 0 {
		t.Fatalf("expected resident bytes 0, got %d", got)
	}
	if got := budget.TotalBudget(); got != newTotal {
		t.Fatalf("expected total budget %d, got %d", newTotal, got)
	}
	if got := slru.MaxBytes(); got != newTotal {
		t.Fatalf("expected SLRU maxBytes %d, got %d", newTotal, got)
	}
}
