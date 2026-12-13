# bitcask-store

A Bitcask-style key-value store in Go: an append-only data file with an
in-memory index from key to file offset. It is the storage design behind Riak
Bitcask and the idea behind LSM write-ahead logs, in about 380 lines with 9
tests.

```
$ bitcask -dir /tmp/kvdemo put name amrithesh
stored "name"
$ bitcask -dir /tmp/kvdemo put city vijayapura
stored "city"
$ bitcask -dir /tmp/kvdemo list
city = vijayapura
name = amrithesh
$ bitcask -dir /tmp/kvdemo del city
deleted "city"
$ bitcask -dir /tmp/kvdemo stats
{
  "keys": 1,
  "file_bytes": 70,
  "live_bytes": 53,
  "waste": 0.24285714285714288
}
```

## What it does

- `Put`, `Get`, `Delete`, `Keys`, `Stats`, `Compact`, `Close` - the whole
  surface of a key-value store, no more.
- **Append-only writes.** A write is one sequential append, so it never has to
  seek and a crash can only lose a suffix of the file, never corrupt what came
  before it.
- **Reads are one index lookup plus one read at an offset**, so read cost does
  not grow with the size of the store.
- **Tombstones.** A delete appends a delete record instead of editing in place.
- **Compaction** rewrites only live records into a new file and swaps it in, so
  the file stops growing forever.
- **Crash recovery.** Every record carries a CRC32. On open the store scans the
  file, rebuilds the index, and truncates a torn tail left by a crash mid-write.

## How it works

```
write:   Put("name","amrithesh")
              │
              ▼
      data.log: [hdr|name|amrithesh] [hdr|city|vijayapura] [hdr|name|amrithesh-v2]
                    ▲                     ▲                     ▲
index:  name ───────┘                     │                     │
        city ─────────────────────────────┘        name now points here
```

**Record layout** (big-endian):

| bytes | field | why |
| --- | --- | --- |
| 1 | flag | 0 = put, 1 = delete (tombstone) |
| 4 | key length | |
| 4 | value length | |
| 4 | CRC32 | of the 9 header bytes + key + value |
| n | key | |
| m | value | |

**Why the CRC is the interesting part.** A crash during a write leaves a
partial record at the end of the file. Without a checksum you cannot tell a
truncated record from a valid short one, and you would either serve garbage or
refuse to open the store. With it, `Open` stops at the first record that does
not check out, truncates the file back to that boundary, and carries on - which
is exactly what `TestTornWriteIsDroppedOnOpen` simulates by appending six stray
bytes and checking the good record still reads.

**Why compaction is a swap, not an edit.** The compacted file is written to a
temporary path, `Sync`ed, and then `Rename`d over the original. Rename is
atomic on POSIX, so a crash during compaction leaves either the old file or the
new one, never a half-written mess. Compaction also sorts keys while rewriting,
which makes the resulting file easy to reason about.

**Why the index is not persisted.** It is rebuilt by scanning the file at
startup - O(file size) once, then every read is O(1). That is the trade Bitcask
makes: the whole key set must fit in memory, and in exchange writes are as cheap
as appending bytes.

## Key files

| File | What is inside |
| --- | --- |
| `store/store.go` | Record encoding, `Open`/`load`, `Put`, `Get`, `Delete`, `Compact`, `Stats`. |
| `store/store_test.go` | 9 tests: round trip, overwrite, delete, reopen, compaction, torn write recovery, checksum corruption, ordering, empty key. |
| `cmd/bitcask/main.go` | CLI: `put`, `get`, `del`, `list`, `stats`, `compact`. |
| `go.mod` | Module definition. No dependencies. |

## How to run

Needs Go 1.22 or newer.

```bash
go test ./...
go build -o bitcask ./cmd/bitcask

./bitcask -dir /tmp/kvdemo put name amrithesh
./bitcask -dir /tmp/kvdemo get name
./bitcask -dir /tmp/kvdemo list
./bitcask -dir /tmp/kvdemo del name
./bitcask -dir /tmp/kvdemo stats
./bitcask -dir /tmp/kvdemo compact
```

## What I learned

- **A checksum turns "probably fine" into "provably fine".** The torn-write test
  is three lines of setup - append six bytes - and it is the difference between
  a store you trust after a crash and one you hope about.
- **Accounting for dead bytes is easy to forget.** My first version counted
  every write as live data, so `waste` stayed at 0.00 and compaction looked
  useless on exactly the workload it exists for. The test asserted waste > 0.5
  after 200 overwrites and caught it.
- **The file handle has to be read-write.** Compaction and delete both read old
  records through the same handle they append with; opening it write-only made
  those reads fail.
- **Append-only plus an index is a real design, not a toy.** No B-tree, no
  page cache, no WAL-plus-tree - and it still gives durable, ordered,
  O(1)-read storage as long as the keys fit in memory.

## Limits and next steps

- The index must fit in RAM; the key set is the limiting factor.
- One file per store, no sharding across multiple data files.
- No `Sync()` on every write: durability is "whatever the OS flushed", which is
  the usual default and not a crash-safe guarantee for the last few writes.
- No range scans beyond `Keys()` in sorted order.
- Next steps: a hint file to speed up startup (Bitcask's actual trick),
  per-write `fsync` option, key expiry, and a size-triggered background
  compaction.

## AI assistance

Built with an AI pair programmer (Instinct) writing code, tests and this README
alongside me. The design, the debugging (the live-bytes accounting bug above)
and running the tests were done in the same session. Treat it as AI-assisted
work, not purely hand-written code.
