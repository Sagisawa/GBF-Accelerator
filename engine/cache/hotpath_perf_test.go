package cache

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestLoadDiskMetaFast_NoBodyReopenForCheckedPlainAssets(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, 16)
	defer mgr.Close()

	// 1. Freshly saved uncompressed PNG has ceChecked=true; metadata fast path must
	// never open the body file on disk.
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89plain")
	if !mgr.Save("/assets/1795000000/img/unit.png", map[string]string{"content-type": "image/png", "etag": `"png-1"`}, pngBytes) {
		t.Fatal("Save png failed")
	}
	mgr.ClearRAM()
	mgr.ceBodyProbes.Store(0)

	for i := 0; i < 10; i++ {
		item, src := mgr.GetMetadataWithNamespace("gbf", "/assets/1795000000/img/unit.png")
		if item == nil || src != "DISK" {
			t.Fatalf("iter %d: expected DISK metadata hit, got item=%v src=%q", i, item, src)
		}
		if item.ContentEncoding != "" {
			t.Fatalf("iter %d: expected empty ce for png, got %q", i, item.ContentEncoding)
		}
	}
	if probes := mgr.ceBodyProbes.Load(); probes != 0 {
		t.Fatalf("expected 0 body opens for freshly saved ceChecked png, got %d", probes)
	}

	// 2. Legacy .ext without ce for an uncompressed PNG: probed ONCE on first hit,
	// then cached in diskMetaShards with ceChecked=true so subsequent hits do 0 opens.
	legacyDir := filepath.Join(dir, "assets", "legacy")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyPNG := filepath.Join(legacyDir, "old.png")
	if err := os.WriteFile(legacyPNG, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(legacyPNG)
	if err != nil {
		t.Fatal(err)
	}
	legacyExt := fmt.Sprintf(`{"ns":"gbf","ct":"image/png","v":1,"verified":true,"size":%d,"mtime":%d}`, fi.Size(), fi.ModTime().UnixNano())
	if err := os.WriteFile(legacyPNG+".ext", []byte(legacyExt), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr.ceBodyProbes.Store(0)
	for i := 0; i < 10; i++ {
		item, src := mgr.GetMetadataWithNamespace("gbf", "/assets/legacy/old.png")
		if item == nil || src != "DISK" {
			t.Fatalf("legacy png iter %d: expected DISK hit, got item=%v src=%q", i, item, src)
		}
		if item.ContentEncoding != "" {
			t.Fatalf("legacy png iter %d: expected empty ce, got %q", i, item.ContentEncoding)
		}
	}
	if probes := mgr.ceBodyProbes.Load(); probes != 1 {
		t.Fatalf("expected exactly 1 body open for legacy uncompressed png across 10 lookups, got %d", probes)
	}

	// 3. Legacy .ext without ce for a gzip JS asset: probed ONCE, backfills "gzip",
	// and serves "gzip" from memory on subsequent hits without reopening disk.
	legacyJS := filepath.Join(legacyDir, "old_gz.js")
	gzData := gzipBytes([]byte(`define([],function(){return 42;});`))
	if err := os.WriteFile(legacyJS, gzData, 0o644); err != nil {
		t.Fatal(err)
	}
	fiJS, err := os.Stat(legacyJS)
	if err != nil {
		t.Fatal(err)
	}
	legacyJSExt := fmt.Sprintf(`{"ns":"gbf","ct":"application/javascript","v":1,"verified":true,"size":%d,"mtime":%d}`, fiJS.Size(), fiJS.ModTime().UnixNano())
	if err := os.WriteFile(legacyJS+".ext", []byte(legacyJSExt), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr.ceBodyProbes.Store(0)
	for i := 0; i < 10; i++ {
		item, src := mgr.GetMetadataWithNamespace("gbf", "/assets/legacy/old_gz.js")
		if item == nil || src != "DISK" {
			t.Fatalf("legacy gz js iter %d: expected DISK hit, got item=%v src=%q", i, item, src)
		}
		if item.ContentEncoding != "gzip" {
			t.Fatalf("legacy gz js iter %d: expected backfilled gzip ce, got %q", i, item.ContentEncoding)
		}
	}
	if probes := mgr.ceBodyProbes.Load(); probes != 1 {
		t.Fatalf("expected exactly 1 body open for legacy gzip js across 10 lookups, got %d", probes)
	}
}

func TestMetaIndex_CECheckedFlagBackwardForwardCompat(t *testing.T) {
	base := t.TempDir()
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89compat")

	m1 := NewManager(base, 16)
	if !m1.Save("/assets/1795000000/img/compat.png", map[string]string{"content-type": "image/png", "etag": `"c1"`}, pngBytes) {
		t.Fatal("save compat.png failed")
	}
	m1.Close()

	// Verify file stays MetaIndexVersion2 (compatible with older sidecar binaries such as accPart1).
	indexPath := filepath.Join(base, MetaIndexFileName)
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read meta index: %v", err)
	}
	if ver := binary.LittleEndian.Uint32(raw[8:12]); ver != MetaIndexVersion2 {
		t.Fatalf("meta index version = %d, want %d (must stay V2 for sidecar compat)", ver, MetaIndexVersion2)
	}

	// Reload in m2: ceChecked bit is restored so metadata hit needs 0 body opens even without .ext.
	m2 := NewManager(base, 16)
	defer m2.Close()
	m2.waitMetaIndexLoad(0)

	pPNG, _ := m2.ResolvePathWithNamespace("gbf", "/assets/1795000000/img/compat.png")
	_ = os.Remove(pPNG + ".ext")

	m2.ceBodyProbes.Store(0)
	for i := 0; i < 5; i++ {
		item, src := m2.GetMetadataWithNamespace("gbf", "/assets/1795000000/img/compat.png")
		if item == nil || src != "DISK" || item.ETag != `"c1"` {
			t.Fatalf("iter %d: expected DISK hit from V2 index, got item=%v src=%q", i, item, src)
		}
	}
	if probes := m2.ceBodyProbes.Load(); probes != 0 {
		t.Fatalf("expected 0 body opens after loading V2 meta.idx with ceChecked bit, got %d", probes)
	}

	// Synthesize an older V2 snapshot WITHOUT bit 3 (ceChecked=false) pointing to a gzip JS file
	// with empty ce: new manager must probe once and backfill "gzip" into memory.
	jsPath := filepath.Join(base, "assets", "1795000000", "js", "oldv2.js")
	if err := os.MkdirAll(filepath.Dir(jsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	gzJS := gzipBytes([]byte(`console.log("old-v2");`))
	if err := os.WriteFile(jsPath, gzJS, 0o644); err != nil {
		t.Fatal(err)
	}
	fiJS, err := os.Stat(jsPath)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	buf.Write(metaIndexMagic[:])
	var hdr [12]byte
	binary.LittleEndian.PutUint32(hdr[0:4], MetaIndexVersion2)
	binary.LittleEndian.PutUint32(hdr[4:8], FlagMetaIndexComplete)
	binary.LittleEndian.PutUint32(hdr[8:12], 1)
	buf.Write(hdr[:])
	writeStringLP(&buf, "assets/1795000000/js/oldv2.js")
	writeStringLP(&buf, "gbf")
	var nums [24]byte
	binary.LittleEndian.PutUint64(nums[0:8], uint64(fiJS.ModTime().UnixNano()))
	binary.LittleEndian.PutUint64(nums[8:16], uint64(fiJS.Size()))
	binary.LittleEndian.PutUint64(nums[16:24], uint64(fiJS.ModTime().Unix()))
	buf.Write(nums[:])
	writeStringLP(&buf, "application/javascript")
	writeStringLP(&buf, "") // legacy missing ce
	writeStringLP(&buf, `"oldv2-etag"`)
	writeStringLP(&buf, "")
	_ = buf.WriteByte(1 | 2 | 4) // NO bit 3 (ceChecked=false)
	var crcBuf [4]byte
	binary.LittleEndian.PutUint32(crcBuf[:], crc32.ChecksumIEEE(buf.Bytes()))
	buf.Write(crcBuf[:])
	if err := os.WriteFile(indexPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	m3 := NewManager(base, 16)
	defer m3.Close()
	m3.waitMetaIndexLoad(0)
	m3.ceBodyProbes.Store(0)

	for i := 0; i < 5; i++ {
		item, src := m3.GetMetadataWithNamespace("gbf", "/assets/1795000000/js/oldv2.js")
		if item == nil || src != "DISK" {
			t.Fatalf("m3 iter %d: expected DISK hit, got item=%v src=%q", i, item, src)
		}
		if item.ContentEncoding != "gzip" {
			t.Fatalf("m3 iter %d: expected gzip backfilled from legacy V2 entry, got %q", i, item.ContentEncoding)
		}
	}
	if probes := m3.ceBodyProbes.Load(); probes != 1 {
		t.Fatalf("expected exactly 1 body probe for legacy V2 entry without bit 3, got %d", probes)
	}

	// Synthesize an older V2 snapshot WITHOUT bit 3 for an uncompressed PNG:
	// first hit probes once and marks metaIndexDirty so Close() persists bit 3,
	// meaning the next Manager instance needs 0 body probes.
	plainPath := filepath.Join(base, "assets", "1795000000", "img", "oldv2_plain.png")
	if err := os.MkdirAll(filepath.Dir(plainPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plainPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	fiPlain, err := os.Stat(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	var bufPlain bytes.Buffer
	bufPlain.Write(metaIndexMagic[:])
	binary.LittleEndian.PutUint32(hdr[0:4], MetaIndexVersion2)
	binary.LittleEndian.PutUint32(hdr[4:8], FlagMetaIndexComplete)
	binary.LittleEndian.PutUint32(hdr[8:12], 1)
	bufPlain.Write(hdr[:])
	writeStringLP(&bufPlain, "assets/1795000000/img/oldv2_plain.png")
	writeStringLP(&bufPlain, "gbf")
	binary.LittleEndian.PutUint64(nums[0:8], uint64(fiPlain.ModTime().UnixNano()))
	binary.LittleEndian.PutUint64(nums[8:16], uint64(fiPlain.Size()))
	binary.LittleEndian.PutUint64(nums[16:24], uint64(fiPlain.ModTime().Unix()))
	bufPlain.Write(nums[:])
	writeStringLP(&bufPlain, "image/png")
	writeStringLP(&bufPlain, "")
	writeStringLP(&bufPlain, `"oldv2-plain-etag"`)
	writeStringLP(&bufPlain, "")
	_ = bufPlain.WriteByte(1 | 2 | 4) // NO bit 3
	binary.LittleEndian.PutUint32(crcBuf[:], crc32.ChecksumIEEE(bufPlain.Bytes()))
	bufPlain.Write(crcBuf[:])
	if err := os.WriteFile(indexPath, bufPlain.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	m4 := NewManager(base, 16)
	m4.waitMetaIndexLoad(0)
	m4.ceBodyProbes.Store(0)
	if item, src := m4.GetMetadataWithNamespace("gbf", "/assets/1795000000/img/oldv2_plain.png"); item == nil || src != "DISK" || item.ContentEncoding != "" {
		t.Fatalf("m4 expected DISK hit with empty ce, got item=%+v src=%q", item, src)
	}
	if probes := m4.ceBodyProbes.Load(); probes != 1 {
		t.Fatalf("m4 expected 1 probe for legacy uncompressed V2 entry, got %d", probes)
	}
	m4.Close() // must persist upgraded ceChecked bit to meta.idx

	m5 := NewManager(base, 16)
	defer m5.Close()
	m5.waitMetaIndexLoad(0)
	m5.ceBodyProbes.Store(0)
	if item, src := m5.GetMetadataWithNamespace("gbf", "/assets/1795000000/img/oldv2_plain.png"); item == nil || src != "DISK" || item.ETag != `"oldv2-plain-etag"` {
		t.Fatalf("m5 expected DISK hit from persisted ceChecked index, got item=%+v src=%q", item, src)
	}
	if probes := m5.ceBodyProbes.Load(); probes != 0 {
		t.Fatalf("m5 expected 0 body probes after m4 persisted ceChecked bit on close, got %d", probes)
	}
}

func TestCommitDiskTempFile_EncodingConsistency(t *testing.T) {
	base := t.TempDir()
	mgr := NewManager(base, 16)
	defer mgr.Close()

	// 1. Gzip body with empty header -> backfills "gzip" and sets ceChecked=true.
	gzData := gzipBytes([]byte(`define([],function(){return "big";});`))
	tf, tp, gen, err := mgr.CreateDiskTempFile("gbf", "/assets/1795000000/js/spilled_gz.js")
	if err != nil {
		t.Fatalf("CreateDiskTempFile: %v", err)
	}
	if _, err := tf.Write(gzData); err != nil {
		_ = tf.Close()
		t.Fatal(err)
	}
	_ = tf.Close()

	item, ok := mgr.CommitDiskTempFile("gbf", "/assets/1795000000/js/spilled_gz.js",
		map[string]string{"content-type": "application/javascript"}, tp, int64(len(gzData)), gen)
	if !ok || item == nil {
		t.Fatal("expected CommitDiskTempFile to succeed with gzip backfill")
	}
	if item.ContentEncoding != "gzip" {
		t.Fatalf("expected backfilled gzip tag, got %q", item.ContentEncoding)
	}

	// 2. Zstd body with empty header -> backfills "zstd".
	zstdData := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x20, 0x00, 0x01, 0x00, 0x00}
	tf2, tp2, gen2, err := mgr.CreateDiskTempFile("gbf", "/assets/1795000000/js/spilled_zstd.js")
	if err != nil {
		t.Fatalf("CreateDiskTempFile zstd: %v", err)
	}
	_, _ = tf2.Write(zstdData)
	_ = tf2.Close()

	item2, ok2 := mgr.CommitDiskTempFile("gbf", "/assets/1795000000/js/spilled_zstd.js",
		map[string]string{"content-type": "application/javascript"}, tp2, int64(len(zstdData)), gen2)
	if !ok2 || item2 == nil || item2.ContentEncoding != "zstd" {
		t.Fatalf("expected zstd backfill, got ok=%v item=%+v", ok2, item2)
	}

	// 3. Contradictory header (gzip body declared as "br") -> rejected BEFORE overwriting existing valid file.
	existingBytes := []byte("console.log('good-existing');")
	if !mgr.Save("/assets/1795000000/js/protected.js", map[string]string{"content-type": "application/javascript"}, existingBytes) {
		t.Fatal("Save protected.js failed")
	}
	tf3, tp3, gen3, err := mgr.CreateDiskTempFile("gbf", "/assets/1795000000/js/protected.js")
	if err != nil {
		t.Fatalf("CreateDiskTempFile conflict: %v", err)
	}
	_, _ = tf3.Write(gzData)
	_ = tf3.Close()

	if item3, ok3 := mgr.CommitDiskTempFile("gbf", "/assets/1795000000/js/protected.js",
		map[string]string{"content-type": "application/javascript", "content-encoding": "br"}, tp3, int64(len(gzData)), gen3); ok3 || item3 != nil {
		t.Fatalf("expected conflicting gzip/br temp commit to be rejected, got ok=%v item=%+v", ok3, item3)
	}
	if _, err := os.Stat(tp3); !os.IsNotExist(err) {
		t.Fatalf("expected rejected temp file to be removed, stat err=%v", err)
	}
	finalPath, _ := mgr.ResolvePathWithNamespace("gbf", "/assets/1795000000/js/protected.js")
	gotBytes, err := os.ReadFile(finalPath)
	if err != nil || !bytes.Equal(gotBytes, existingBytes) {
		t.Fatalf("expected existing valid file to remain intact after rejected commit, got len=%d err=%v", len(gotBytes), err)
	}
	if _, metaExists := mgr.getDiskMeta(makeRAMKey("gbf", "assets/1795000000/js/protected.js")); !metaExists {
		t.Fatal("expected pre-existing valid diskMeta entry to remain intact after rejected temp commit")
	}
}

func TestMetaIndex_PeriodicFlushDebounced(t *testing.T) {
	base := t.TempDir()
	mgr := NewManager(base, 16)

	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89debounce")
	if !mgr.Save("/assets/1795000000/img/seed.png", map[string]string{"content-type": "image/png"}, pngBytes) {
		t.Fatal("seed save failed")
	}

	// Simulate a flush that just happened now: 600 dirty writes within the debounce window
	// must NOT rewrite meta.idx on disk until Close() or debounce window expiry.
	indexPath := filepath.Join(base, MetaIndexFileName)
	_ = os.Remove(indexPath)
	mgr.metaLastFlushUnixNano.Store(time.Now().UnixNano())
	mgr.metaWritesSinceFlush.Store(0)

	for i := 0; i < 600; i++ {
		mgr.markMetaIndexDirty()
	}
	time.Sleep(50 * time.Millisecond)

	if _, err := os.Stat(indexPath); !os.IsNotExist(err) {
		t.Fatalf("expected periodic meta.idx flush to be debounced within %v window", metaIndexMinFlushInterval)
	}
	if !mgr.metaIndexDirty.Load() {
		t.Fatal("expected metaIndexDirty to remain true while debounced")
	}

	// Close() must still flush dirty index unconditionally.
	mgr.Close()
	if _, err := os.Stat(indexPath); err != nil {
		t.Fatalf("expected Close() to flush debounced meta.idx, stat err=%v", err)
	}
}

func TestSingleFlightSharedHitsAndIndexedCacheCheck(t *testing.T) {
	base := t.TempDir()
	mgr := NewManager(base, 16)
	defer mgr.Close()

	// Verify SingleFlight shared hits counter.
	sf := mgr.SingleFlight()
	gate := make(chan struct{})
	started := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		_, _ = sf.Do("gbf:/assets/shared.js", func() (interface{}, error) {
			close(started)
			<-gate
			return "ok", nil
		})
	}()
	<-started
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			_, _ = sf.Do("gbf:/assets/shared.js", func() (interface{}, error) {
				return "unexpected", nil
			})
		}()
	}
	// Wait briefly until both followers are waiting before releasing leader.
	deadline := time.Now().Add(500 * time.Millisecond)
	for sf.Waiters("gbf:/assets/shared.js") < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	close(gate)
	wg.Wait()

	if got := sf.SharedHits(); got != 2 {
		t.Fatalf("SingleFlight.SharedHits() = %d, want 2", got)
	}

	// Verify HasIndexedCacheWithNamespace returns true for disk-indexed items.
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89idx")
	if !mgr.Save("/assets/1795000000/img/indexed.png", map[string]string{"content-type": "image/png"}, pngBytes) {
		t.Fatal("save indexed.png failed")
	}
	mgr.ClearRAM()
	if !mgr.HasIndexedCacheWithNamespace("gbf", "/assets/1795000000/img/indexed.png") {
		t.Fatal("expected HasIndexedCacheWithNamespace to return true for indexed disk item")
	}
}

func TestLoadDiskMetaFast_SkipsTokenShardLockWhenVerifiedAndChecked(t *testing.T) {
	base := t.TempDir()
	mgr := NewManager(base, 16)
	defer mgr.Close()

	const urlPath = "/assets/1795000000/img/lockfree_304.png"
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89lockfree")
	if !mgr.Save(urlPath, map[string]string{"content-type": "image/png", "etag": `"lf-1"`}, pngBytes) {
		t.Fatal("Save failed")
	}
	mgr.ClearRAM()

	// Hold the asset's tokenShard mutex to simulate a concurrent disk write/rename
	// on another asset hashed to the same 1-of-16 token shard.
	shard, _ := mgr.tokenShardFor("gbf", "assets/1795000000/img/lockfree_304.png")
	shard.mu.Lock()
	done := make(chan struct{})
	var gotItem *CacheItem
	var gotSrc string
	go func() {
		defer close(done)
		gotItem, gotSrc = mgr.GetMetadataWithNamespace("gbf", urlPath)
	}()

	select {
	case <-done:
		shard.mu.Unlock()
	case <-time.After(300 * time.Millisecond):
		shard.mu.Unlock()
		<-done
		t.Fatal("warm verified+ceChecked loadDiskMetaFast blocked on tokenShard.mu")
	}

	if gotItem == nil || gotSrc != "DISK" || gotItem.ETag != `"lf-1"` {
		t.Fatalf("unexpected metadata result: item=%+v src=%q", gotItem, gotSrc)
	}
}

func TestVerifyAndGetMetadata_AsyncExtUpgradeDrainsOnClose(t *testing.T) {
	base := t.TempDir()
	mgr := NewManager(base, 16)

	const cleanKey = "assets/1795000000/img/async_ext_verify.png"
	p, ok := mgr.ResolvePathWithNamespace("gbf", cleanKey)
	if !ok {
		t.Fatal("resolve path failed")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	pngBytes := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{0x22}, 128)...)
	if err := os.WriteFile(p, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}

	item, src := mgr.VerifyAndGetMetadataWithNamespace("gbf", "/"+cleanKey)
	if item == nil || src != "DISK" || item.Data != nil {
		t.Fatalf("unexpected verify metadata hit: item=%+v src=%q", item, src)
	}
	metaEntry, hasMeta := mgr.getDiskMeta(makeRAMKey("gbf", cleanKey))
	if !hasMeta || !metaEntry.verified || !metaEntry.ceChecked {
		t.Fatalf("expected immediate in-memory verified+ceChecked entry, got hasMeta=%v entry=%+v", hasMeta, metaEntry)
	}

	// Close drains persistQueue so the async .ext upgrade must be persisted on disk.
	mgr.Close()
	extBytes, err := os.ReadFile(p + ".ext")
	if err != nil {
		t.Fatalf("expected async .ext file to exist after Close(), err=%v", err)
	}
	parsed, ok := parseExtFile(extBytes)
	if !ok || !parsed.Verified || parsed.Size != fi.Size() || parsed.MTimeNano != fi.ModTime().UnixNano() {
		t.Fatalf("unexpected persisted .ext metadata: ok=%v parsed=%+v", ok, parsed)
	}
}
