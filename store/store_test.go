package store

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPutGet(t *testing.T) {
	db := openTemp(t)
	if err := db.Put("name", "amrithesh"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	value, ok, err := db.Get("name")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !ok || value != "amrithesh" {
		t.Fatalf("Get = %q, %v; want amrithesh, true", value, ok)
	}
}

func TestGetMissingKey(t *testing.T) {
	db := openTemp(t)
	value, ok, err := db.Get("nope")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if ok || value != "" {
		t.Fatalf("missing key returned %q, %v", value, ok)
	}
}

func TestOverwriteKeepsLatestValue(t *testing.T) {
	db := openTemp(t)
	_ = db.Put("k", "first")
	_ = db.Put("k", "second")
	value, ok, _ := db.Get("k")
	if !ok || value != "second" {
		t.Fatalf("Get = %q, %v; want second", value, ok)
	}
	if db.Len() != 1 {
		t.Fatalf("Len = %d, want 1", db.Len())
	}
}

func TestDeleteHidesKey(t *testing.T) {
	db := openTemp(t)
	_ = db.Put("k", "v")
	if err := db.Delete("k"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok, _ := db.Get("k"); ok {
		t.Fatal("deleted key is still readable")
	}
	if db.Len() != 0 {
		t.Fatalf("Len = %d, want 0", db.Len())
	}
	if err := db.Delete("never-existed"); err != nil {
		t.Fatalf("deleting a missing key should be a no-op, got %v", err)
	}
}

func TestReopenPersistsData(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 100; i++ {
		if err := db.Put(fmt.Sprintf("key-%d", i), fmt.Sprintf("value-%d", i)); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	_ = db.Delete("key-50")
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	if reopened.Len() != 99 {
		t.Fatalf("Len after reopen = %d, want 99", reopened.Len())
	}
	value, ok, err := reopened.Get("key-99")
	if err != nil || !ok || value != "value-99" {
		t.Fatalf("Get after reopen = %q, %v, %v", value, ok, err)
	}
	if _, ok, _ := reopened.Get("key-50"); ok {
		t.Fatal("deleted key came back after reopen")
	}
}

func TestCompactReclaimsSpaceAndKeepsData(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Overwrite the same key many times: the file grows, live data does not.
	for i := 0; i < 200; i++ {
		if err := db.Put("hot", fmt.Sprintf("value-%d", i)); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	for i := 0; i < 20; i++ {
		_ = db.Put(fmt.Sprintf("cold-%d", i), "x")
	}
	_ = db.Delete("cold-0")

	before := db.Stats()
	if before.Waste < 0.5 {
		t.Fatalf("expected mostly dead data, waste = %.2f", before.Waste)
	}
	if err := db.Compact(); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	after := db.Stats()
	if after.FileBytes >= before.FileBytes {
		t.Fatalf("file did not shrink: %d -> %d", before.FileBytes, after.FileBytes)
	}
	if after.Waste > 0.01 {
		t.Fatalf("waste after compaction = %.3f, want ~0", after.Waste)
	}
	value, ok, err := db.Get("hot")
	if err != nil || !ok || value != "value-199" {
		t.Fatalf("after compaction Get = %q, %v, %v", value, ok, err)
	}
	if db.Len() != 20 {
		t.Fatalf("Len after compaction = %d, want 20", db.Len())
	}
	_ = db.Close()

	// The compacted file must also load cleanly from scratch.
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after compaction: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if reopened.Len() != 20 {
		t.Fatalf("reopened Len = %d, want 20", reopened.Len())
	}
}

func TestTornWriteIsDroppedOnOpen(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = db.Put("good", "value")
	_ = db.Close()

	// Simulate a crash in the middle of a write: half a record at the end.
	path := filepath.Join(dir, "data.log")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	if _, err := file.Write([]byte{0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatalf("write partial record: %v", err)
	}
	_ = file.Close()

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen with torn tail: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	value, ok, err := reopened.Get("good")
	if err != nil || !ok || value != "value" {
		t.Fatalf("good record lost after torn write: %q, %v, %v", value, ok, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() != int64(len(encodeRecord(flagPut, "good", "value"))) {
		t.Fatalf("torn tail was not truncated: size = %d", info.Size())
	}

	// The store must still accept new writes afterwards.
	if err := reopened.Put("after", "recovery"); err != nil {
		t.Fatalf("Put after recovery: %v", err)
	}
	if value, ok, _ := reopened.Get("after"); !ok || value != "recovery" {
		t.Fatalf("write after recovery failed: %q, %v", value, ok)
	}
}

func TestCorruptChecksumDetected(t *testing.T) {
	dir := t.TempDir()
	db, _ := Open(dir)
	_ = db.Put("key", "value")
	_ = db.Close()

	path := filepath.Join(dir, "data.log")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	raw[len(raw)-1] ^= 0xFF // flip a bit in the value
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if _, ok, _ := reopened.Get("key"); ok {
		t.Fatal("a record with a broken checksum must not be served")
	}
}

func TestKeysAreSorted(t *testing.T) {
	db := openTemp(t)
	for _, key := range []string{"c", "a", "b"} {
		_ = db.Put(key, "v")
	}
	keys := db.Keys()
	want := []string{"a", "b", "c"}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("Keys = %v, want %v", keys, want)
		}
	}
}

func TestEmptyKeyRejected(t *testing.T) {
	db := openTemp(t)
	if err := db.Put("", "v"); err == nil {
		t.Fatal("expected an error for an empty key")
	}
}
