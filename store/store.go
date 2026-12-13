// Package store implements a Bitcask-style key-value store: an append-only
// data file plus an in-memory index from key to file offset.
//
// The design is deliberately boring, and that is the point:
//
//   - every write appends a record to one file, so a write is sequential and
//     fast, and a crash can only lose a suffix (never corrupt earlier data);
//   - reads are one index lookup plus one read at an offset, so they do not
//     depend on how much data is stored;
//   - a delete is a tombstone record, not an in-place edit;
//   - the file grows forever, so compaction rewrites only live records.
//
// Record layout (all integers big-endian):
//
//	flag    1 byte   0 = put, 1 = delete
//	keyLen  4 bytes
//	valLen  4 bytes
//	crc     4 bytes  CRC32 of the 9 header bytes + key + value
//	key     keyLen bytes
//	value   valLen bytes
//
// The CRC is what makes a torn write detectable: a half-written record at the
// end of the file fails its checksum, and Open truncates the file back to the
// last good record instead of serving garbage.
package store

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

const (
	flagPut    byte = 0
	flagDelete byte = 1
	headerSize      = 13
)

// ErrCorrupt is returned when a record does not match its checksum.
var ErrCorrupt = errors.New("store: corrupt record")

// Stats describes a store's shape.
type Stats struct {
	Keys      int   `json:"keys"`
	FileBytes int64 `json:"file_bytes"`
	LiveBytes int64 `json:"live_bytes"`
	// Waste is how much of the file compaction would reclaim, 0-1.
	Waste float64 `json:"waste"`
}

// Store is an open Bitcask directory.
type Store struct {
	mu    sync.RWMutex
	dir   string
	path  string
	file  *os.File
	index map[string]int64 // key -> offset of its newest record
	size  int64            // bytes in the data file
	live  int64            // bytes of live records
}

// Open opens (or creates) a store in dir and rebuilds the index by scanning
// the data file.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create dir: %w", err)
	}
	s := &Store{
		dir:   dir,
		path:  filepath.Join(dir, "data.log"),
		index: make(map[string]int64),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(s.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open data file: %w", err)
	}
	s.file = file
	return s, nil
}

// load scans the file once, rebuilding the index and dropping a torn tail.
func (s *Store) load() error {
	file, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // a fresh store
		}
		return fmt.Errorf("open data file: %w", err)
	}
	defer func() { _ = file.Close() }()

	var offset int64
	for {
		record, consumed, err := readRecordAt(file, offset)
		if err != nil {
			break // torn or corrupt tail: everything after here is unusable
		}
		if record.deleted {
			delete(s.index, record.key)
		} else {
			s.index[record.key] = offset
			s.live += consumed
		}
		offset += consumed
	}
	s.size = offset

	// If the file is longer than the last good record, cut the tail off so
	// future appends start at a record boundary.
	if info, err := file.Stat(); err == nil && info.Size() > offset {
		if err := os.Truncate(s.path, offset); err != nil {
			return fmt.Errorf("truncate torn tail: %w", err)
		}
	}
	return nil
}

// Put stores a value for a key, appending a new record.
func (s *Store) Put(key, value string) error {
	if key == "" {
		return errors.New("store: empty key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendLocked(flagPut, key, value)
}

// Get returns the value for a key and whether it exists.
func (s *Store) Get(key string) (string, bool, error) {
	s.mu.RLock()
	offset, ok := s.index[key]
	s.mu.RUnlock()
	if !ok {
		return "", false, nil
	}

	s.mu.RLock()
	file := s.file
	s.mu.RUnlock()

	record, _, err := readRecordAt(file, offset)
	if err != nil {
		return "", false, err
	}
	if record.deleted {
		return "", false, nil
	}
	return record.value, true, nil
}

// Delete removes a key by appending a tombstone. The old record stays on disk
// until the next compaction.
func (s *Store) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	offset, exists := s.index[key]
	if !exists {
		return nil // deleting a missing key is not an error
	}
	if err := s.appendLocked(flagDelete, key, ""); err != nil {
		return err
	}
	delete(s.index, key)
	// The superseded record is dead weight now.
	if record, consumed, err := readRecordAt(s.file, offset); err == nil && !record.deleted {
		s.live -= consumed
	}
	return nil
}

func (s *Store) appendLocked(flag byte, key, value string) error {
	// An overwrite makes the previous record dead weight, so its bytes stop
	// counting as live. Without this the waste ratio stays at zero and
	// compaction looks pointless on exactly the workload that needs it.
	if flag == flagPut {
		if old, exists := s.index[key]; exists {
			if previous, consumed, err := readRecordAt(s.file, old); err == nil && !previous.deleted {
				s.live -= consumed
			}
		}
	}

	record := encodeRecord(flag, key, value)
	if _, err := s.file.Write(record); err != nil {
		return fmt.Errorf("append: %w", err)
	}
	if flag == flagPut {
		s.index[key] = s.size
		s.live += int64(len(record))
	}
	s.size += int64(len(record))
	return nil
}

// Keys returns every live key in sorted order.
func (s *Store) Keys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([]string, 0, len(s.index))
	for key := range s.index {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// Len reports how many live keys there are.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.index)
}

// Stats reports keys, file size and how much space compaction would reclaim.
func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	waste := 0.0
	if s.size > 0 {
		waste = 1 - float64(s.live)/float64(s.size)
	}
	return Stats{Keys: len(s.index), FileBytes: s.size, LiveBytes: s.live, Waste: waste}
}

// Compact rewrites the data file with only live records, then swaps it in.
//
// The new file is written and synced first, then renamed over the old one, so a
// crash during compaction leaves the original file intact.
func (s *Store) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tempPath := filepath.Join(s.dir, "data.log.compact")
	temp, err := os.OpenFile(tempPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("create compact file: %w", err)
	}

	newIndex := make(map[string]int64, len(s.index))
	var offset int64
	keys := make([]string, 0, len(s.index))
	for key := range s.index {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		record, _, err := readRecordAt(s.file, s.index[key])
		if err != nil {
			_ = temp.Close()
			return err
		}
		if record.deleted {
			continue
		}
		encoded := encodeRecord(flagPut, record.key, record.value)
		if _, err := temp.Write(encoded); err != nil {
			_ = temp.Close()
			return fmt.Errorf("write compact file: %w", err)
		}
		newIndex[key] = offset
		offset += int64(len(encoded))
	}

	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("sync compact file: %w", err)
	}
	if err := temp.Close(); err != nil {
		return err
	}

	if err := s.file.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, s.path); err != nil {
		return fmt.Errorf("swap compact file: %w", err)
	}

	file, err := os.OpenFile(s.path, os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("reopen data file: %w", err)
	}
	s.file = file
	s.index = newIndex
	s.size = offset
	s.live = offset
	return nil
}

// Close flushes and closes the data file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// --- record encoding -------------------------------------------------------

type record struct {
	flag    byte
	key     string
	value   string
	deleted bool
}

func encodeRecord(flag byte, key, value string) []byte {
	buf := make([]byte, headerSize+len(key)+len(value))
	buf[0] = flag
	putUint32(buf[1:5], uint32(len(key)))
	putUint32(buf[5:9], uint32(len(value)))
	copy(buf[headerSize:], key)
	copy(buf[headerSize+len(key):], value)
	sum := crc32.NewIEEE()
	_, _ = sum.Write(buf[:9])
	_, _ = sum.Write(buf[headerSize:])
	putUint32(buf[9:13], sum.Sum32())
	return buf
}

// readRecordAt reads one record at offset and returns it with its byte length.
func readRecordAt(file *os.File, offset int64) (record, int64, error) {
	header := make([]byte, headerSize)
	if _, err := file.ReadAt(header, offset); err != nil {
		if err == io.EOF {
			return record{}, 0, io.ErrUnexpectedEOF
		}
		return record{}, 0, err
	}
	flag := header[0]
	keyLen := int(getUint32(header[1:5]))
	valLen := int(getUint32(header[5:9]))
	wantCRC := getUint32(header[9:13])
	if flag != flagPut && flag != flagDelete {
		return record{}, 0, ErrCorrupt
	}
	if keyLen < 0 || valLen < 0 || keyLen+valLen > 1<<30 {
		return record{}, 0, ErrCorrupt
	}

	body := make([]byte, keyLen+valLen)
	if _, err := file.ReadAt(body, offset+headerSize); err != nil {
		return record{}, 0, io.ErrUnexpectedEOF
	}

	sum := crc32.NewIEEE()
	_, _ = sum.Write(header[:9])
	_, _ = sum.Write(body)
	gotCRC := sum.Sum32()
	if gotCRC != wantCRC {
		return record{}, 0, ErrCorrupt
	}

	return record{
		flag:    flag,
		key:     string(body[:keyLen]),
		value:   string(body[keyLen:]),
		deleted: flag == flagDelete,
	}, int64(headerSize + keyLen + valLen), nil
}

func putUint32(dst []byte, v uint32) {
	dst[0] = byte(v >> 24)
	dst[1] = byte(v >> 16)
	dst[2] = byte(v >> 8)
	dst[3] = byte(v)
}

func getUint32(src []byte) uint32 {
	return uint32(src[0])<<24 | uint32(src[1])<<16 | uint32(src[2])<<8 | uint32(src[3])
}
