package cache

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"strings"
	"sync"
)

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }
func (eofReader) ReadByte() (byte, error)  { return 0, io.EOF }

var (
	gzipReaderPool sync.Pool
	scanBufPool    = sync.Pool{
		New: func() any { return new([8192]byte) },
	}
)

func acquireGzipReader(r io.Reader) (*gzip.Reader, error) {
	if pooled := gzipReaderPool.Get(); pooled != nil {
		gr := pooled.(*gzip.Reader)
		if err := gr.Reset(r); err != nil {
			_ = gr.Reset(eofReader{})
			gzipReaderPool.Put(gr)
			return nil, err
		}
		return gr, nil
	}
	return gzip.NewReader(r)
}

func releaseGzipReader(gr *gzip.Reader) error {
	closeErr := gr.Close()
	_ = gr.Reset(eofReader{})
	gzipReaderPool.Put(gr)
	return closeErr
}

// asciiLowerTrimSpace trims whitespace (matching bytes.TrimSpace) and ASCII-lowercases
// up to len(buf) bytes into buf so isHTMLContent checks avoid bytes.ToLower heap allocations
// and UTF-8 decoding on binary asset headers.
func asciiLowerTrimSpace(buf *[512]byte, src []byte) []byte {
	if len(src) > len(buf) {
		src = src[:len(buf)]
	}
	trimmed := bytes.TrimSpace(src)
	out := buf[:len(trimmed)]
	for i, b := range trimmed {
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		out[i] = b
	}
	return out
}

var nonHtmlExts = []string{
	".png", ".jpg", ".jpeg", ".gif", ".webp", ".mp3", ".wav", ".webm",
	".ogg", ".m4a",
	".js", ".mjs", ".cjs", ".css", ".json", ".wasm", ".woff", ".woff2", ".ttf", ".otf", ".mp4",
}

func hasSuffixFoldASCII(s, lowerSuffix string) bool {
	if len(s) < len(lowerSuffix) {
		return false
	}
	tail := s[len(s)-len(lowerSuffix):]
	for i := 0; i < len(lowerSuffix); i++ {
		c := tail[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerSuffix[i] {
			return false
		}
	}
	return true
}

// hasTextAssetExtension reports whether path refers to a cached text-based asset
// (.js/.mjs/.cjs/.css/.json) whose valid uncompressed payload must never contain
// raw NUL (0x00) bytes. Case-insensitive, O(1), and zero-allocation.
func hasTextAssetExtension(path string) bool {
	return hasSuffixFoldASCII(path, ".js") ||
		hasSuffixFoldASCII(path, ".mjs") ||
		hasSuffixFoldASCII(path, ".cjs") ||
		hasSuffixFoldASCII(path, ".css") ||
		hasSuffixFoldASCII(path, ".json")
}

// isTextAssetExtension reports whether cleanLower refers to a cached text-based asset
// whose valid payload must never contain raw NUL (0x00) bytes.
func isTextAssetExtension(cleanLower string) bool {
	return hasTextAssetExtension(cleanLower)
}

func containsNULByte(data []byte) bool {
	return bytes.IndexByte(data, 0x00) >= 0
}

func isAllZero(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	for _, b := range data {
		if b != 0x00 {
			return false
		}
	}
	return true
}

func isZstdMagic(data []byte) bool {
	return len(data) >= 4 && data[0] == 0x28 && data[1] == 0xb5 && data[2] == 0x2f && data[3] == 0xfd
}

func isOpaqueCompressedEncoding(contentEncoding string) bool {
	ce := strings.ToLower(strings.TrimSpace(contentEncoding))
	return ce != "" && ce != "identity" && ce != "gzip"
}

func readerContainsNULByte(r io.Reader) (bool, error) {
	buf := scanBufPool.Get().(*[8192]byte)
	defer scanBufPool.Put(buf)
	for {
		n, err := r.Read(buf[:])
		if n > 0 && containsNULByte(buf[:n]) {
			return true, nil
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func readerIsAllZero(r io.Reader) (bool, error) {
	buf := scanBufPool.Get().(*[8192]byte)
	defer scanBufPool.Put(buf)
	for {
		n, err := r.Read(buf[:])
		if n > 0 && !isAllZero(buf[:n]) {
			return false, nil
		}
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func isAssetExtension(cleanLower string) bool {
	for _, ext := range nonHtmlExts {
		if strings.HasSuffix(cleanLower, ext) {
			return true
		}
	}
	return false
}

func isHTMLContent(sampleLower []byte) bool {
	return bytes.HasPrefix(sampleLower, []byte("<!doctype")) ||
		bytes.HasPrefix(sampleLower, []byte("<html")) ||
		bytes.HasPrefix(sampleLower, []byte("<head")) ||
		bytes.HasPrefix(sampleLower, []byte("<body")) ||
		bytes.HasPrefix(sampleLower, []byte("<h1")) ||
		bytes.HasPrefix(sampleLower, []byte("<title")) ||
		bytes.Contains(sampleLower, []byte("<title>502")) ||
		bytes.Contains(sampleLower, []byte("<title>503")) ||
		bytes.Contains(sampleLower, []byte("<title>504")) ||
		bytes.Contains(sampleLower, []byte("502 bad gateway")) ||
		bytes.Contains(sampleLower, []byte("503 service")) ||
		bytes.Contains(sampleLower, []byte("504 gateway time-out"))
}

func isImageExtension(cleanLower string) bool {
	return strings.HasSuffix(cleanLower, ".png") ||
		strings.HasSuffix(cleanLower, ".jpg") ||
		strings.HasSuffix(cleanLower, ".jpeg") ||
		strings.HasSuffix(cleanLower, ".webp") ||
		strings.HasSuffix(cleanLower, ".gif")
}

func isImageMagic(sample []byte) bool {
	if bytes.HasPrefix(sample, []byte("\x89PNG\r\n\x1a\n")) {
		return true
	}
	if bytes.HasPrefix(sample, []byte("\xff\xd8\xff")) {
		return true
	}
	if len(sample) >= 12 && bytes.HasPrefix(sample, []byte("RIFF")) && bytes.Equal(sample[8:12], []byte("WEBP")) {
		return true
	}
	if bytes.HasPrefix(sample, []byte("GIF87a")) || bytes.HasPrefix(sample, []byte("GIF89a")) {
		return true
	}
	return false
}

func checkMagicBytes(cleanLower string, sample []byte) bool {
	if isImageExtension(cleanLower) {
		if strings.HasSuffix(cleanLower, ".png") && bytes.HasPrefix(sample, []byte("\x89PNG\r\n\x1a\n")) {
			return true
		}
		if (strings.HasSuffix(cleanLower, ".jpg") || strings.HasSuffix(cleanLower, ".jpeg")) && bytes.HasPrefix(sample, []byte("\xff\xd8\xff")) {
			return true
		}
		if strings.HasSuffix(cleanLower, ".webp") && len(sample) >= 12 && bytes.HasPrefix(sample, []byte("RIFF")) && bytes.Equal(sample[8:12], []byte("WEBP")) {
			return true
		}
		if strings.HasSuffix(cleanLower, ".gif") && (bytes.HasPrefix(sample, []byte("GIF87a")) || bytes.HasPrefix(sample, []byte("GIF89a"))) {
			return true
		}
		// If the extension does not match the exact format (e.g. Cygames upstream files having .png
		// extension but actually encoded as JPEG/JFIF or WebP), accept any valid image magic bytes.
		return isImageMagic(sample)
	} else if strings.HasSuffix(cleanLower, ".wav") {
		if len(sample) < 12 || !bytes.HasPrefix(sample, []byte("RIFF")) || !bytes.Equal(sample[8:12], []byte("WAVE")) {
			return false
		}
	} else if strings.HasSuffix(cleanLower, ".ogg") {
		if !bytes.HasPrefix(sample, []byte("OggS")) {
			return false
		}
	} else if strings.HasSuffix(cleanLower, ".woff2") {
		if !bytes.HasPrefix(sample, []byte("wOF2")) {
			return false
		}
	} else if strings.HasSuffix(cleanLower, ".woff") {
		if !bytes.HasPrefix(sample, []byte("wOFF")) {
			return false
		}
	} else if strings.HasSuffix(cleanLower, ".wasm") {
		if !bytes.HasPrefix(sample, []byte("\x00asm")) {
			return false
		}
	} else if strings.HasSuffix(cleanLower, ".ttf") || strings.HasSuffix(cleanLower, ".otf") {
		if !bytes.HasPrefix(sample, []byte("\x00\x01\x00\x00")) &&
			!bytes.HasPrefix(sample, []byte("OTTO")) &&
			!bytes.HasPrefix(sample, []byte("true")) {
			return false
		}
	}
	return true
}

func readGzipSample(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func validateCompleteGzipStream(cleanLower string, r io.Reader) bool {
	gr, err := acquireGzipReader(r)
	if err != nil {
		return false
	}
	var buf [512]byte
	n, readErr := readGzipSample(gr, buf[:])
	if readErr != nil && readErr != io.EOF {
		_ = releaseGzipReader(gr)
		return false
	}
	if n == 0 {
		_ = releaseGzipReader(gr)
		return false
	}
	isText := isTextAssetExtension(cleanLower)
	if isAssetExtension(cleanLower) {
		sample := buf[:n]
		if isText && containsNULByte(sample) {
			_ = releaseGzipReader(gr)
			return false
		}
		var lowerBuf [512]byte
		sampleLower := asciiLowerTrimSpace(&lowerBuf, sample)
		if isHTMLContent(sampleLower) {
			_ = releaseGzipReader(gr)
			return false
		}
		if !checkMagicBytes(cleanLower, sample) {
			_ = releaseGzipReader(gr)
			return false
		}
	}
	if isText {
		hasNUL, scanErr := readerContainsNULByte(gr)
		if scanErr != nil || hasNUL {
			_ = releaseGzipReader(gr)
			return false
		}
	} else if _, copyErr := io.Copy(io.Discard, gr); copyErr != nil {
		_ = releaseGzipReader(gr)
		return false
	}
	if closeErr := releaseGzipReader(gr); closeErr != nil {
		return false
	}
	return true
}

// IsValidCacheContent validates a complete asset payload in memory.
// For gzip-compressed data, it verifies decompression, non-truncation, CRC32/ISIZE checksums,
// HTML rejection, and inner magic bytes.
func IsValidCacheContent(cleanPath, contentType string, data []byte) bool {
	return IsValidCacheContentWithEncoding(cleanPath, contentType, "", data)
}

// IsValidCacheContentWithEncoding validates a complete asset payload in memory while respecting
// non-gzip compressed Content-Encoding (such as br/zstd/deflate) so compressed bitstreams that
// legitimately contain 0x00 bytes are never false-positived as corrupted plaintext.
func IsValidCacheContentWithEncoding(cleanPath, contentType, contentEncoding string, data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if strings.Contains(strings.ToLower(contentType), "text/html") {
		return false
	}

	cleanLower := strings.ToLower(cleanPath)

	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		return validateCompleteGzipStream(cleanLower, bytes.NewReader(data))
	}

	if isZstdMagic(data) || isOpaqueCompressedEncoding(contentEncoding) {
		return !isAllZero(data)
	}

	if !isAssetExtension(cleanLower) {
		return true
	}

	if isTextAssetExtension(cleanLower) && containsNULByte(data) {
		return false
	}

	sample := data
	if len(data) > 512 {
		sample = data[:512]
	}

	var lowerBuf [512]byte
	sampleLower := asciiLowerTrimSpace(&lowerBuf, sample)
	if isHTMLContent(sampleLower) {
		return false
	}

	return checkMagicBytes(cleanLower, sample)
}

// IsValidCacheSample validates either a complete payload (isComplete=true) or a streaming
// prefix sample (isComplete=false) that may be lawfully truncated at a chunk boundary.
func IsValidCacheSample(cleanPath, contentType string, sample []byte, isComplete bool) bool {
	return IsValidCacheSampleWithEncoding(cleanPath, contentType, "", sample, isComplete)
}

// IsValidCacheSampleWithEncoding validates a complete payload or streaming prefix sample
// while respecting non-gzip Content-Encoding (br/zstd/deflate).
func IsValidCacheSampleWithEncoding(cleanPath, contentType, contentEncoding string, sample []byte, isComplete bool) bool {
	if isComplete {
		return IsValidCacheContentWithEncoding(cleanPath, contentType, contentEncoding, sample)
	}
	if len(sample) == 0 {
		return false
	}
	if strings.Contains(strings.ToLower(contentType), "text/html") {
		return false
	}

	cleanLower := strings.ToLower(cleanPath)
	if !isAssetExtension(cleanLower) {
		if len(sample) >= 2 && sample[0] == 0x1f && sample[1] == 0x8b {
			gr, err := acquireGzipReader(bytes.NewReader(sample))
			if err != nil {
				return false
			}
			var buf [512]byte
			n, readErr := readGzipSample(gr, buf[:])
			_ = releaseGzipReader(gr)
			if readErr != nil && readErr != io.ErrUnexpectedEOF && readErr != io.EOF {
				return false
			}
			return n > 0
		}
		return true
	}

	// If gzip compressed, attempt to decompress a prefix sample
	if len(sample) >= 2 && sample[0] == 0x1f && sample[1] == 0x8b {
		gr, err := acquireGzipReader(bytes.NewReader(sample))
		if err != nil {
			return false
		}
		var buf [512]byte
		n, readErr := readGzipSample(gr, buf[:])
		_ = releaseGzipReader(gr)
		if readErr != nil && readErr != io.ErrUnexpectedEOF && readErr != io.EOF {
			return false
		}
		if n == 0 {
			return false
		}
		decomp := buf[:n]
		if isTextAssetExtension(cleanLower) && containsNULByte(decomp) {
			return false
		}
		var lowerBuf [512]byte
		decompLower := asciiLowerTrimSpace(&lowerBuf, decomp)
		if isHTMLContent(decompLower) {
			return false
		}
		if readErr == io.ErrUnexpectedEOF && len(decompLower) > 0 && decompLower[0] == '<' && n < 64 {
			return false
		}
		return checkMagicBytes(cleanLower, decomp)
	}

	if isZstdMagic(sample) || isOpaqueCompressedEncoding(contentEncoding) {
		return !(len(sample) >= 16 && isAllZero(sample))
	}

	if isTextAssetExtension(cleanLower) && containsNULByte(sample) {
		return false
	}

	chunk := sample
	if len(sample) > 512 {
		chunk = sample[:512]
	}
	var lowerBuf [512]byte
	chunkLower := asciiLowerTrimSpace(&lowerBuf, chunk)
	if isHTMLContent(chunkLower) {
		return false
	}

	return checkMagicBytes(cleanLower, chunk)
}

// IsValidCacheFile validates a cached asset file on disk.
// For uncompressed binary files it reads only the first 512 bytes; for uncompressed text assets
// it streams the file to reject NUL-corrupted payloads; for gzip-compressed files it streams
// through gzip.Reader so truncation, checksum errors, and decompressed NUL bytes are caught.
func IsValidCacheFile(cleanPath, contentType, filePath string) bool {
	return IsValidCacheFileWithEncoding(cleanPath, contentType, "", filePath)
}

type cacheStreamCheckStatus uint8

const (
	cacheStreamOK cacheStreamCheckStatus = iota
	cacheStreamIOError
	cacheStreamCorrupted
)

// validateOpenedCacheStream validates an already-opened asset stream from its leading
// header bytes and remaining reader. Single source of truth shared by
// IsValidCacheFileWithEncoding and Manager.probeDiskBodyMeta.
func validateOpenedCacheStream(
	cleanLower, contentEncoding string,
	head []byte,
	headerReadErr error,
	rest io.Reader,
) cacheStreamCheckStatus {
	if len(head) == 0 {
		return cacheStreamCorrupted
	}
	if len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b {
		if !validateCompleteGzipStream(cleanLower, io.MultiReader(bytes.NewReader(head), rest)) {
			return cacheStreamCorrupted
		}
		return cacheStreamOK
	}
	if isZstdMagic(head) || isOpaqueCompressedEncoding(contentEncoding) {
		if !isAllZero(head) {
			return cacheStreamOK
		}
		if headerReadErr != nil {
			// Entire file fit in head and was all zero bytes.
			return cacheStreamCorrupted
		}
		allZeroRest, scanErr := readerIsAllZero(rest)
		if scanErr != nil {
			return cacheStreamIOError
		}
		if allZeroRest {
			return cacheStreamCorrupted
		}
		return cacheStreamOK
	}
	if !isAssetExtension(cleanLower) {
		return cacheStreamOK
	}
	if isTextAssetExtension(cleanLower) {
		if containsNULByte(head) {
			return cacheStreamCorrupted
		}
		if headerReadErr == nil {
			hasNUL, scanErr := readerContainsNULByte(rest)
			if scanErr != nil {
				return cacheStreamIOError
			}
			if hasNUL {
				return cacheStreamCorrupted
			}
		}
	}
	var lowerBuf [512]byte
	sampleLower := asciiLowerTrimSpace(&lowerBuf, head)
	if isHTMLContent(sampleLower) {
		return cacheStreamCorrupted
	}
	if !checkMagicBytes(cleanLower, head) {
		return cacheStreamCorrupted
	}
	return cacheStreamOK
}

// IsValidCacheFileWithEncoding validates a cached asset file on disk while respecting
// non-gzip compressed Content-Encoding (br/zstd/deflate).
func IsValidCacheFileWithEncoding(cleanPath, contentType, contentEncoding, filePath string) bool {
	if strings.Contains(strings.ToLower(contentType), "text/html") {
		return false
	}
	f, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer f.Close()

	fi, sErr := f.Stat()
	if sErr != nil || fi.Size() <= 0 {
		return false
	}

	var header [512]byte
	n, rErr := io.ReadFull(f, header[:])
	if (rErr != nil && rErr != io.EOF && rErr != io.ErrUnexpectedEOF) || n == 0 {
		return false
	}

	return validateOpenedCacheStream(strings.ToLower(cleanPath), contentEncoding, header[:n], rErr, f) == cacheStreamOK
}

// CanEarlyStream performs fast-rejection check on the first chunk of an asset stream.
// It verifies that the chunk does not contain HTML error pages and matches expected magic bytes.
// If the payload is gzip-compressed and cannot be conclusively validated from this chunk alone,
// it returns false so the proxy can fall back to the conservative batch read path.
func CanEarlyStream(cleanPath, contentType string, chunk []byte) bool {
	return IsValidCacheSample(cleanPath, contentType, chunk, false)
}

// CanEarlyStreamWithEncoding is the encoding-aware counterpart to CanEarlyStream.
func CanEarlyStreamWithEncoding(cleanPath, contentType, contentEncoding string, chunk []byte) bool {
	return IsValidCacheSampleWithEncoding(cleanPath, contentType, contentEncoding, chunk, false)
}
